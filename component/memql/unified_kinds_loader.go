package memql

// unified_kinds_loader.go bundles the unified loaders for the five
// kinds with dedicated parsers (shape, provider, tool, builtin,
// prompt). Each loader is a thin wrapper around baseloader.LoadOne /
// LoadMany; the only construct-specific bits are the parser fn and
// the registry callback. The Prompt loader still owns its template-
// sidecar resolution + JSON-schema compilation inline since neither
// step is generic.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"strings"
	"text/template"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/znasllc-io/memql/component/language/ast"
	languageParser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql/baseloader"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// extractAdapter bridges ExtractKeywordSlices to the
// baseloader.Slice contract.
func extractAdapter(content, keyword string) []baseloader.Slice {
	src := ExtractKeywordSlices(content, keyword)
	out := make([]baseloader.Slice, len(src))
	for i, s := range src {
		out[i] = baseloader.Slice{Name: s.Name, Source: s.Source}
	}
	return out
}

// LoadUnifiedShapes walks the new tree, parses every `shape NAME
// { ... }` block through the langparser's load-time path, and upserts
// the resulting ShapeDefinition into the supplied registry.
//
// memql#315 (sub-epic #309 / #306 child C) migrated the parsing
// half off the hand-rolled parseShapeMemQL onto langparser.ParseShapeDecl
// + the in-package shapeDeclToShapeDefinition converter. The
// hand-rolled parser is unreferenced from production code after this
// child; tests in shape_parser_test.go still exercise it pending the
// final deletion in #306 child D (#310).
func LoadUnifiedShapes(logger *slog.Logger, registry *ShapeRegistry, report ...*LoadReport) (int, error) {
	return loadUnifiedShapesFromTree(memqldsl.Tree(), logger, registry, report...)
}

func loadUnifiedShapesFromTree(tree fs.FS, logger *slog.Logger, registry *ShapeRegistry, report ...*LoadReport) (int, error) {
	if registry == nil {
		return 0, fmt.Errorf("shape registry is nil")
	}
	sink := newBaseloaderSink()
	n, err := baseloader.LoadOne[ShapeDefinition](
		logger,
		"memql.unifiedShapeLoader",
		"shape",
		baseloader.ReadAllFrom(tree, logger),
		extractAdapter,
		func(origin string, raw []byte) (*ShapeDefinition, error) {
			decl, err := languageParser.ParseShapeDecl(string(raw))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", origin, err)
			}
			shape, err := shapeDeclToShapeDefinition(decl, origin)
			if err != nil {
				return nil, err
			}
			shape.Origin = strings.TrimSuffix(origin, ":"+shape.Name)
			shape.declaredNamespace = declaredNamespaceForDomainFromTree(tree, NamespaceFromFilePath(shape.Origin))
			return shape, nil
		},
		registry.Upsert,
		sink,
	)
	firstReport(report).FoldSink("shapes", n, sink)
	return n, err
}

// LoadUnifiedProviders walks the new tree, parses every `provider
// NAME { ... }` block, and upserts into the registry. Provider files
// bundle a vendor base + all its models in one file.
//
// As of sub-epic #309 child #316, the langparser handles the
// `provider NAME { ... }` struct form natively
// (langparser.ParseProviderDecl). This loader slices each provider
// out of the per-file source, parses it through the langparser, and
// converts the resulting *ast.ProviderDecl to a *ProviderConfig via
// providerDeclToProviderConfig. The legacy hand-rolled
// parseProviderMemQL is unreferenced from this loader path and will
// be deleted in sub-epic #306 child #310.
//
// Each parsed config gets a CLIENT instantiated via newAIProvider
// before the registry entry is written. Without that step the
// registry holds the Config but Available stays false and the AI
// runtime rejects every lookup with "provider <name> not available"
// (see ai_runtime.go's entry.Available check). The legacy
// loadAIProviders walked the providers and called newAIProvider;
// that step was lost when Pass 3 of the DSL restructure retired the
// legacy walk. Re-attaching it here keeps the unified-loader path
// self-contained.
//
// @base providers (vendor-level entries with no concrete model, used
// only for @extends inheritance) are registered with Available=false
// on purpose: they're metadata, not callable.
func LoadUnifiedProviders(logger *slog.Logger, registry *ProviderRegistry, report ...*LoadReport) (int, error) {
	return loadUnifiedProvidersFromTree(memqldsl.Tree(), true, logger, registry, report...)
}

func loadUnifiedProvidersFromTree(tree fs.FS, connect bool, logger *slog.Logger, registry *ProviderRegistry, report ...*LoadReport) (int, error) {
	if registry == nil {
		return 0, fmt.Errorf("provider registry is nil")
	}
	rep := firstReport(report)

	// Two-pass load. Pass 1 registers every @base provider so the
	// inheritance lookup in pass 2 can find them regardless of file
	// order. Pass 2 walks every non-base provider, fills in fields
	// the child left empty (Type / Auth) from its @extends parent,
	// then instantiates the SDK client via newAIProvider. The single-
	// pass loader fails when the file places bases after their
	// children (which dsl/providers/providers.memql does today --
	// `openai` is at line 379 but children like audio15 / chat54
	// land at lines 27..) because the resolver runs before the base
	// is in the registry.
	files := baseloader.ReadAllFrom(tree, logger)
	all := make([]parsedProviderConfig, 0, 64)
	for _, raw := range files {
		for _, slice := range extractAdapter(raw.Content, "provider") {
			origin := raw.Path + ":" + slice.Name
			decl, err := languageParser.ParseProviderDecl(slice.Source)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedProviderLoader: parse failed",
						"file", raw.Path, "provider", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedProviderLoader", Keyword: "provider", Name: slice.Name, File: raw.Path, Phase: "parse", Err: err.Error()})
				continue
			}
			cfg, err := providerDeclToProviderConfig(decl)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedProviderLoader: convert failed",
						"file", raw.Path, "provider", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedProviderLoader", Keyword: "provider", Name: slice.Name, File: raw.Path, Phase: "convert", Err: err.Error()})
				continue
			}
			if cfg == nil {
				continue
			}
			all = append(all, parsedProviderConfig{cfg: cfg, origin: origin})
		}
	}

	// A record whose declared job is refused (provider_job.go) is a skip like
	// any other record the loader cannot use: reported, and not registered.
	refused := func(p parsedProviderConfig, err error) {
		file, name, _ := strings.Cut(p.origin, ":")
		if logger != nil {
			logger.Warn("memql.unifiedProviderLoader: record refused",
				"file", file, "provider", name, "error", err)
		}
		rep.AddSkip(baseloader.Skip{Component: "memql.unifiedProviderLoader", Keyword: "provider", Name: name, File: file, Phase: "validate", Err: err.Error()})
	}
	total := registerParsedProvidersWithClients(logger, registry, all, connect, refused)
	rep.AddRegistered("providers", total)
	if logger != nil {
		logger.Info("memql.unifiedProviderLoader: registered",
			"keyword", "provider", "count", total)
	}
	return total, nil
}

// parsedProviderConfig pairs a converted *ProviderConfig with its
// source origin (file:name) for diagnostics. registerParsedProviders
// consumes a slice of these.
type parsedProviderConfig struct {
	cfg    *ProviderConfig
	origin string
}

// registerParsedProviders runs the two-pass registration that turns a
// slice of parsed provider configs into registry entries, and returns
// the count actually registered. Split out of LoadUnifiedProviders so
// the @disabled skip + @base->child propagation rules are unit-testable
// without touching the on-disk DSL tree.
//
// Pass 1 registers every enabled @base (Available=false on purpose --
// bases are @extends targets, not callable). Pass 2 walks the children,
// resolves @extends inheritance, instantiates the SDK client, and
// registers each.
//
// @disabled handling (provider-lifecycle epic #1078):
//   - A @disabled @base is never registered, and every child that
//     @extends it is skipped (propagation) -- so a keyless vendor lane
//     turns off cleanly with no "registered as unavailable" warnings.
//   - An individually @disabled child is skipped on its own.
//
// Skipped providers emit no auth resolution and no warning -- only a
// debug line -- which is the whole point: they stay in the tree for a
// future re-enable without polluting boot logs.
func registerParsedProviders(logger *slog.Logger, registry *ProviderRegistry, all []parsedProviderConfig) int {
	return registerParsedProvidersWithClients(logger, registry, all, true, nil)
}

// registerParsedProvidersWithClients is registerParsedProviders with the two
// things the loader decides: whether clients are built, and where a record it
// refuses is reported. A nil refused still leaves the record unregistered.
func registerParsedProvidersWithClients(logger *slog.Logger, registry *ProviderRegistry, all []parsedProviderConfig, connect bool, refused func(parsedProviderConfig, error)) int {
	refuse := func(p parsedProviderConfig, err error) {
		if refused != nil {
			refused(p, err)
			return
		}
		if logger != nil {
			logger.Warn("memql.unifiedProviderLoader: record refused", "provider", p.cfg.Name, "error", err)
		}
	}
	// Collect the @disabled @base names up front so pass 2 can
	// propagate the disable to every child that @extends one. A
	// disabled base is never registered, so a child extending it
	// would otherwise boot with Type="" / no auth and warn -- the
	// explicit set lets us skip the child cleanly instead.
	disabledBases := make(map[string]bool)
	for _, p := range all {
		// Record EVERY parsed name -- including the disabled ones that
		// never become entries below -- so a dangling @defaultProvider can
		// be told apart from a deliberately-off lane (memql#3616).
		registry.markDeclared(p.cfg.Name)
		if p.cfg.Base && p.cfg.Disabled {
			disabledBases[strings.TrimSpace(p.cfg.Name)] = true
		}
	}

	// Pass 1: register bases. Available=false on purpose; their only
	// role is to be the target of @extends inheritance. A @disabled
	// base is skipped entirely (not registered) -- its lane is off.
	for _, p := range all {
		if !p.cfg.Base {
			continue
		}
		if p.cfg.Disabled {
			if logger != nil {
				logger.Debug("memql.unifiedProviderLoader: skipping @disabled base provider",
					"provider", p.cfg.Name)
			}
			continue
		}
		// A base serves no call, so it declares no job (provider_job.go).
		if err := validateProviderJob(*p.cfg); err != nil {
			refuse(p, err)
			continue
		}
		registry.setEntry(&ProviderConfigEntry{Config: *p.cfg})
	}

	// Pass 2: resolve extends + instantiate client + register child.
	//
	// The availability tally is accumulated rather than logged as it goes
	// (epic memql#4440): whether an unavailable provider deserves a WARN
	// depends on whether ANY other provider resolved, which is not known
	// until the walk finishes. See reportProviderAvailability.
	total := 0
	available := 0
	var unavailable []unavailableProvider
	authValues := rememberAuthValues()
	for _, p := range all {
		if p.cfg.Base {
			if !p.cfg.Disabled {
				total++ // enabled bases count toward "registered" even though they're not callable
			}
			continue
		}
		// Skip a disabled provider: an individually @disabled child,
		// or one whose @extends base is @disabled (propagation). No
		// register, no auth resolution -> zero "registered as
		// unavailable" warnings for the disabled lane.
		if p.cfg.Disabled {
			if logger != nil {
				logger.Debug("memql.unifiedProviderLoader: skipping @disabled provider",
					"provider", p.cfg.Name)
			}
			continue
		}
		if base := strings.TrimSpace(p.cfg.Extends); base != "" && disabledBases[base] {
			if logger != nil {
				logger.Debug("memql.unifiedProviderLoader: skipping provider; its @extends base is @disabled",
					"provider", p.cfg.Name, "base", base)
			}
			continue
		}
		entry := &ProviderConfigEntry{Config: *p.cfg}
		resolveProviderExtends(&entry.Config, registry)
		// The job a record declares is checked HERE, once its base has given
		// it a type: whether it is a vendor's text model is not known before.
		if err := validateProviderJob(entry.Config); err != nil {
			refuse(p, err)
			continue
		}
		// So is how an Anthropic record asks for structured output: a word
		// the provider would not act on is a request the model refuses.
		if err := validateAnthropicStructuredParam(entry.Config); err != nil {
			refuse(p, err)
			continue
		}
		// Analysis checks definitions, never resolves live secrets or constructs clients.
		if !connect {
			registry.setEntry(entry)
			total++
			continue
		}
		resolvedAuth, authErr := resolveAuthPlaceholdersWith(entry.Config.Auth, authValues)
		if authErr != nil {
			entry.err = authErr
			unavailable = append(unavailable, unavailableProvider{
				name:   entry.Config.Name,
				kind:   entry.Config.Type,
				reason: "auth resolution failed",
				err:    authErr,
			})
			registry.setEntry(entry)
			total++
			continue
		}
		entry.Config.Auth = resolvedAuth
		client, clientErr := newAIProvider(entry.Config)
		// A RECORD THE CLUSTER CANNOT PAY FOR KEEPS ITS CLIENT (design record
		// 2026-11-21, part 2). A vendor's text record builds on a cluster with
		// no account at that vendor, because a person's API key can pay
		// through it. It registers exactly as it did when it failed to build
		// -- unavailable, with the same sentence -- so every reader of
		// Available, the boot summary and the readiness model are unchanged;
		// only the account path (vendor_account.go) uses the client it kept.
		if clientErr == nil {
			if accountless, ok := client.(clusterAccountless); ok {
				if missing := accountless.ClusterAccountMissing(); missing != nil {
					entry.Client = client
					clientErr = missing
				}
			}
		}
		if clientErr != nil {
			entry.err = clientErr
			unavailable = append(unavailable, unavailableProvider{
				name:   entry.Config.Name,
				kind:   entry.Config.Type,
				reason: "provider client construction failed",
				err:    clientErr,
			})
		} else {
			entry.Client = client
			entry.Available = true
			available++
		}
		registry.setEntry(entry)
		total++
	}

	reportProviderAvailability(logger, available, unavailable)
	return total
}

// unavailableProvider is one provider that registered but cannot be called,
// held until the whole tree has been walked. Collected rather than logged in
// place because the LEVEL these are reported at depends on the final tally --
// see reportProviderAvailability.
type unavailableProvider struct {
	name   string
	kind   string
	reason string
	err    error
}

// KeylessBootSummary is the one line a node with no AI provider configured
// emits at boot (epic memql#4440, design D3).
//
// Exported so the boot test can assert on the exact sentence rather than on a
// regexp that would still pass if the guidance half were dropped -- the
// guidance is the point. An operator reading it must learn where to go, or
// the quieting has traded a wall of warnings for silence.
const KeylessBootSummary = "AI providers not configured; configure in MemQL OS: Settings -> AI providers"

// reportProviderAvailability says what happened to the providers that could
// not be made callable, at the level the SHAPE of the outcome deserves.
//
// TWO STATES, AND THE DISTINCTION IS THE WHOLE FEATURE.
//
//   - NOTHING RESOLVED. Every provider is unavailable, which after epic
//     memql#4440 is the state a freshly installed cluster is in by design:
//     installing spends no inference and asks for no key -- and after epic
//     memql#5088 the cluster has no key to ask for at all. Emitting one warning
//     per provider -- a dozen of them, every boot, on every node -- trains an
//     operator to ignore this component's warnings, which is exactly when the
//     one that matters arrives. So: ONE line, at INFO, naming the count and
//     where to fix it. The per-provider detail moves to DEBUG and stays
//     available in full through `memql provider-auth check`.
//
//   - SOME RESOLVED, SOME DID NOT. Half-configured is the state worth
//     shouting about: somebody seeded a credential and it did not take, or a
//     vendor lane was half-migrated. The per-provider WARNs stay exactly as
//     they were.
//
// Silence therefore means ONE thing and one thing only -- "none configured" --
// and that is the state the OS Settings page now owns. If this ever starts
// swallowing a partial failure, the risk D3 named has materialised.
func reportProviderAvailability(logger *slog.Logger, available int, unavailable []unavailableProvider) {
	if logger == nil || len(unavailable) == 0 {
		return
	}
	if available == 0 {
		logger.Info(KeylessBootSummary, "component", ComponentName, "unavailable", len(unavailable))
		for _, u := range unavailable {
			logger.Debug("memql.unifiedProviderLoader: "+u.reason+"; registered as unavailable",
				"provider", u.name, "type", u.kind, "error", u.err)
		}
		return
	}
	for _, u := range unavailable {
		logger.Warn("memql.unifiedProviderLoader: "+u.reason+"; registered as unavailable",
			"provider", u.name, "type", u.kind, "error", u.err)
	}
}

// LoadUnifiedTools walks the new tree, parses every `tool NAME
// { ... }` block through the langparser's load-time path, and
// upserts each into the registry.
//
// memql#317 (sub-epic #309 sibling of #315 / #316) migrated the
// parsing half off the hand-rolled parseToolMemQL onto
// langparser.ParseToolDecl + the in-package toolDeclToTool
// converter. The hand-rolled parser is unreferenced from production
// code after this child; tests in tool_parser_test.go still
// exercise it pending the final deletion in #306 child D (#310).
func LoadUnifiedTools(logger *slog.Logger, registry *ToolRegistry, report ...*LoadReport) (int, error) {
	return loadUnifiedToolsFromTree(memqldsl.Tree(), logger, registry, report...)
}

func loadUnifiedToolsFromTree(tree fs.FS, logger *slog.Logger, registry *ToolRegistry, report ...*LoadReport) (int, error) {
	if registry == nil {
		return 0, fmt.Errorf("tool registry is nil")
	}
	sink := newBaseloaderSink()
	n, err := baseloader.LoadMany[Tool](
		logger,
		"memql.unifiedToolLoader",
		"tool",
		baseloader.ReadAllFrom(tree, logger),
		extractAdapter,
		func(origin string, raw []byte) ([]*Tool, error) {
			decl, err := languageParser.ParseToolDecl(string(raw))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", origin, err)
			}
			// A @disabled tool is skipped entirely (not registered), the
			// same contract providers established (#2606): no UTCP surface,
			// no calltool resolution, re-enable by dropping the annotation.
			// The name is RESERVED so registerFunctionTools cannot
			// regenerate an ungoverned variant from the backing function.
			//
			// It is still CHECKED like any other: a disabled construct is
			// maintained, and re-enabling it is only removing the
			// annotation, so a declaration that would not load -- a field
			// type outside the vocabulary, a @default that is no value of
			// its field's type (memql#5430), a handler that does not parse
			// -- is refused while disabled rather than on the day it is
			// switched back on.
			if decl.Disabled {
				if _, convErr := toolDeclToTool(decl, origin); convErr != nil {
					return nil, convErr
				}
				registry.MarkDisabled(decl.Name)
				if logger != nil {
					logger.Debug("memql.unifiedToolLoader: skipping @disabled tool",
						"tool", decl.Name)
				}
				return nil, nil
			}
			tools, convErr := toolDeclToTool(decl, origin)
			if convErr != nil {
				return nil, convErr
			}
			// AUTHORED tools were never validated (memql#3625). ValidateTool
			// existed and was correct, but its only caller was
			// registerFunctionTools -- which validates the tools the engine
			// GENERATES from functions. A `.memql` tool went decl -> convert ->
			// Upsert untouched, so an unknown handler type, an empty function
			// name and a missing handler all registered and were advertised to
			// the model. A failure here becomes a baseloader Skip, which the
			// strict-boot gate refuses to boot on.
			for _, t := range tools {
				if vErr := ValidateTool(t); vErr != nil {
					return nil, fmt.Errorf("%s: %w", origin, vErr)
				}
			}
			return tools, nil
		},
		registry.Upsert,
		sink,
	)
	firstReport(report).FoldSink("tools", n, sink)
	return n, err
}

// LoadUnifiedBuiltins walks the new tree, parses every `builtin NAME
// { ... }` block through the langparser's load-time path, and upserts
// into the FunctionRegistry (builtins are functions internally).
//
// memql#318 (sub-epic #309 / #306 child C) migrated the parsing half
// off the hand-rolled parseBuiltinMemQL onto
// languageParser.ParseBuiltinDecl + the in-package
// builtinDeclToFunction converter. The hand-rolled parser is
// unreferenced from production after this child; tests in
// builtin_parser_test.go still exercise it pending the final deletion
// in #306 child D (#310).
func LoadUnifiedBuiltins(logger *slog.Logger, registry *FunctionRegistry, report ...*LoadReport) (int, error) {
	return loadUnifiedBuiltinsFromTree(memqldsl.Tree(), logger, registry, report...)
}

func loadUnifiedBuiltinsFromTree(tree fs.FS, logger *slog.Logger, registry *FunctionRegistry, report ...*LoadReport) (int, error) {
	if registry == nil {
		return 0, fmt.Errorf("function registry is nil")
	}
	sink := newBaseloaderSink()
	n, err := baseloader.LoadOne[Function](
		logger,
		"memql.unifiedBuiltinLoader",
		"builtin",
		baseloader.ReadAllFrom(tree, logger),
		extractAdapter,
		func(origin string, raw []byte) (*Function, error) {
			decl, err := languageParser.ParseBuiltinDecl(string(raw))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", origin, err)
			}
			return builtinDeclToFunction(decl, origin)
		},
		registry.Upsert,
		sink,
	)
	firstReport(report).FoldSink("functions", n, sink)
	if err != nil {
		return n, err
	}
	if aliasErr := validateBuiltinAliases(registry); aliasErr != nil {
		return n, aliasErr
	}
	return n, nil
}

// validateBuiltinAliases rejects @alias collisions at load: two builtins
// claiming the same alias, or an alias shadowing a registered primary name.
// The meta-command shim resolves aliases at lookup (#2707), so an ambiguous
// alias would otherwise be settled silently by sorted-name order.
func validateBuiltinAliases(registry *FunctionRegistry) error {
	if registry == nil {
		return nil
	}
	primaries := map[string]bool{}
	registry.Range(func(name string, _ *Function) bool {
		primaries[strings.ToLower(name)] = true
		return true
	})
	claimed := map[string]string{}
	var err error
	registry.Range(func(name string, fn *Function) bool {
		if fn == nil || !fn.IsBuiltin() {
			return true
		}
		for _, alias := range fn.BuiltinAliases {
			key := strings.ToLower(strings.TrimSpace(alias))
			if key == "" {
				continue
			}
			if key == strings.ToLower(name) {
				continue
			}
			if primaries[key] {
				err = fmt.Errorf("builtin %q declares @alias(%q) which shadows a registered function name", name, alias)
				return false
			}
			if prev, dup := claimed[key]; dup && prev != name {
				err = fmt.Errorf("builtins %q and %q both declare @alias(%q); aliases must be unique", prev, name, alias)
				return false
			}
			claimed[key] = name
		}
		return true
	})
	return err
}

// LoadUnifiedPrompts walks the new tree, extracts every `prompt NAME
// { ... }` block through the langparser's load-time path, resolves
// its template (.tmpl sidecar) against the unified FS, compiles the
// input schema, and registers via PromptRegistry.set.
//
// memql#319 (sub-epic #309 / #306 child C) migrated the parsing half
// off the hand-rolled parsePromptMemQL onto
// languageParser.ParsePromptDecl + the in-package
// promptDeclToPromptDecl converter. The hand-rolled parser is
// unreferenced from production after this child; tests under
// prompt_parser_test.go still exercise it pending the final deletion
// in #306 child D (#310).
//
// Prompts can't use the generic helper because the per-slice work
// (template resolution + schema compilation) needs the raw file's
// directory path to resolve sidecar templates. Kept inline for that
// reason.
func LoadUnifiedPrompts(logger *slog.Logger, registry *PromptRegistry, partials *template.Template, report ...*LoadReport) (int, error) {
	return loadUnifiedPromptsFromTree(memqldsl.Tree(), logger, registry, partials, report...)
}

func loadUnifiedPromptsFromTree(tree fs.FS, logger *slog.Logger, registry *PromptRegistry, partials *template.Template, report ...*LoadReport) (int, error) {
	if registry == nil {
		return 0, fmt.Errorf("prompt registry is nil")
	}
	rep := firstReport(report)
	total := 0
	for _, raw := range baseloader.ReadAllFrom(tree, logger) {
		// The offset-bearing slices, so a refusal can name its line.
		for _, slice := range constructDeclarationSlices(raw.Content, "prompt") {
			origin := "unified:" + raw.Path + ":" + slice.Name
			astDecl, err := languageParser.ParsePromptDecl(slice.Source)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedPromptLoader: parse failed",
						"file", raw.Path, "prompt", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedPromptLoader", Keyword: "prompt", Name: slice.Name, File: raw.Path, Phase: "parse", Err: err.Error()})
				continue
			}
			decl, err := promptDeclToPromptDecl(astDecl, origin)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedPromptLoader: convert failed",
						"file", raw.Path, "prompt", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.SkipFor("memql.unifiedPromptLoader", "prompt", slice.Name, raw.Path, "convert", err))
				continue
			}
			// Every prompt declares its level, a @disabled one included
			// (prompt_level_required.go, memql#5426).
			if decl.level == "" {
				levelErr := &PromptLevelMissingError{Line: promptDeclarationLine(raw.Content, slice)}
				if logger != nil {
					logger.Warn("memql.unifiedPromptLoader: prompt declares no @level",
						"file", raw.Path, "prompt", slice.Name, "error", levelErr)
				}
				rep.AddSkip(baseloader.SkipFor("memql.unifiedPromptLoader", "prompt", slice.Name, raw.Path, "level", levelErr))
				continue
			}
			// A @disabled prompt is skipped entirely (not registered, no
			// template resolution), the provider-lifecycle contract (#2606).
			// Deliberately NOT a LoadReport skip: disabling is intentional,
			// not a load failure, so it must not trip strict boot.
			if decl.disabled {
				if logger != nil {
					logger.Debug("memql.unifiedPromptLoader: skipping @disabled prompt",
						"prompt", decl.name)
				}
				continue
			}
			source, err := resolveUnifiedPromptTemplate(decl, raw.Path, tree)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedPromptLoader: template resolve failed",
						"file", raw.Path, "prompt", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedPromptLoader", Keyword: "prompt", Name: slice.Name, File: raw.Path, Phase: "template", Err: err.Error()})
				continue
			}
			tmpl, err := template.Must(partials.Clone()).New(decl.name).Parse(source)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedPromptLoader: template parse failed",
						"prompt", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedPromptLoader", Keyword: "prompt", Name: slice.Name, File: raw.Path, Phase: "template", Err: err.Error()})
				continue
			}
			// Cross-check the template's root-scope reads against the
			// declared inputs (memql#3616). A field the template reads but
			// the body omits is unreachable: additionalProperties:false
			// rejects the key before rendering, so every caller that
			// supplies it fails. Refuse the prompt rather than register a
			// schema that cannot serve its own template.
			if err := validatePromptTemplateFields(decl, tmpl); err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedPromptLoader: template reads an undeclared input",
						"file", raw.Path, "prompt", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedPromptLoader", Keyword: "prompt", Name: slice.Name, File: raw.Path, Phase: "schema", Err: err.Error()})
				continue
			}
			var compiledSchema *jsonschema.Schema
			var inputSchemaSource map[string]any
			if inputSchema, sErr := decl.toInputSchema(); sErr == nil && inputSchema != nil {
				inputSchemaSource = inputSchema
				schemaBytes, mErr := json.Marshal(inputSchema)
				if mErr == nil {
					compiler := jsonschema.NewCompiler()
					compiler.Draft = jsonschema.Draft2019
					if rErr := compiler.AddResource(decl.name, bytes.NewReader(schemaBytes)); rErr == nil {
						if compiled, cErr := compiler.Compile(decl.name); cErr == nil {
							compiledSchema = compiled
						}
					}
				}
			}
			registry.set(&PromptTemplate{
				Name:              decl.name,
				Description:       languageParser.EffectiveDescription(decl.docComment, decl.description),
				Level:             decl.level,
				TemplateSource:    source,
				DefaultProvider:   decl.defaultProvider,
				tmpl:              tmpl,
				inputSchema:       compiledSchema,
				inputSchemaSource: inputSchemaSource,
			})
			total++
		}
	}
	rep.AddRegistered("prompts", total)
	if logger != nil {
		logger.Info("memql.unifiedPromptLoader: registered",
			"component", "memql.unifiedPromptLoader", "count", total)
	}
	return total, nil
}

// fileTopUseClauseRe matches a legacy single-line `use <ns>.<concept>`
// clause anchored at column 0. Form B `use <path>.{ names }` imports
// can span multiple lines and are extracted separately by
// extractFileTopPreamble below.
var fileTopUseClauseRe = regexp.MustCompile(`(?m)^[ \t]*use[ \t]+([A-Za-z_][A-Za-z0-9_]*)\.([A-Za-z_][A-Za-z0-9_]*)[ \t]*$`)

// extractFileTopPreamble returns every file-top `use ...` clause in
// the source -- both Form A (legacy single-binding) and Form B
// (`path.{ names }`) shapes -- joined into a single preamble string
// that the loader re-prepends to each per-seed slice. Form B clauses
// can span multiple lines, so we scan with a small state machine
// rather than a per-line regex.
//
// Stops at the first non-comment, non-blank, non-`use` line --
// typically the first `seed`, `@`, or other construct keyword.
func extractFileTopPreamble(source string) string {
	var out []string
	i := 0
	for i < len(source) {
		// Find start of next logical line.
		lineStart := i
		// Skip leading whitespace within the line.
		for lineStart < len(source) && (source[lineStart] == ' ' || source[lineStart] == '\t') {
			lineStart++
		}
		if lineStart >= len(source) {
			break
		}
		// Detect blank line -- skip and continue.
		if source[lineStart] == '\n' || source[lineStart] == '\r' {
			// advance i past the newline
			for i < len(source) && source[i] != '\n' {
				i++
			}
			if i < len(source) {
				i++
			}
			continue
		}
		// Detect line comment -- skip and continue.
		if lineStart+1 < len(source) && source[lineStart] == '/' && source[lineStart+1] == '/' {
			for i < len(source) && source[i] != '\n' {
				i++
			}
			if i < len(source) {
				i++
			}
			continue
		}
		// `use` keyword followed by whitespace?
		if lineStart+4 <= len(source) && source[lineStart:lineStart+3] == "use" &&
			(source[lineStart+3] == ' ' || source[lineStart+3] == '\t') {
			// Walk to end of this use clause: either end-of-line for
			// Form A, or balanced closing `}` for Form B.
			j := lineStart
			braceDepth := 0
			seenBrace := false
			for j < len(source) {
				ch := source[j]
				if ch == '{' {
					braceDepth++
					seenBrace = true
				} else if ch == '}' {
					braceDepth--
					if seenBrace && braceDepth == 0 {
						j++
						break
					}
				} else if ch == '\n' && !seenBrace {
					break
				}
				j++
			}
			out = append(out, source[lineStart:j])
			// Advance past the terminating newline if present.
			i = j
			if i < len(source) && source[i] == '\n' {
				i++
			}
			continue
		}
		// Hit body / construct keyword. Stop.
		break
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// LoadUnifiedSeeds walks the DSL tree, parses every `seed NAME { ... }`
// block, compiles each into a SeedDefinition, and registers it. Row
// materialization is a separate pass owned by the SeedMaterializer
// (which runs after the database is up and can write rows). This
// loader is parse + collect only.
//
// File shape: each `.memql` file may contain a single file-top
// `use <namespace>.<concept>` clause that binds every `seed NAME { }`
// block in the file to the same target concept. This is the
// canonical authoring pattern -- the role catalog under
// dsl/agents/roles/ packs dozens of seeds per file sharing one use
// clause, and the platform agents (assistant.memql etc.)
// share the same one-use-many-seeds convention even when the count
// is one.
//
// Files that fail to parse or compile are logged + skipped so a
// single bad seed doesn't bring down the rest. A registry-upsert
// failure (duplicate name) is also logged + skipped -- the first
// definition wins, the second is dropped.
//
// Sidecar resolution: when a seed declares @templateFile, the file
// content is loaded into Body's "systemPrompt" field (if not already
// declared), mirroring the agent loader's behavior. The materializer
// passes the body through to the row insert without further sidecar
// handling.
func LoadUnifiedSeeds(logger *slog.Logger, registry *SeedRegistry, report ...*LoadReport) (int, error) {
	return loadUnifiedSeedsFromTree(memqldsl.Tree(), logger, registry, report...)
}

func loadUnifiedSeedsFromTree(tree fs.FS, logger *slog.Logger, registry *SeedRegistry, report ...*LoadReport) (int, error) {
	if registry == nil {
		return 0, fmt.Errorf("seed registry is nil")
	}
	rep := firstReport(report)
	total := 0
	for _, raw := range baseloader.ReadAllFrom(tree, logger) {
		// Extract the file-top preamble (every `use ...` clause,
		// both Form A and Form B) once per file. Each per-seed slice
		// doesn't include the file-top preamble (the
		// ExtractKeywordSlices preamble walk-back stops at the blank
		// line before the seed's annotation cluster), so we re-inject
		// it into every slice we parse.
		preamble := extractFileTopPreamble(raw.Content)

		for _, slice := range ExtractKeywordSlices(raw.Content, "seed") {
			origin := "unified:" + raw.Path + ":" + slice.Name
			source := preamble + slice.Source
			astDecl, err := languageParser.ParseSeedDecl(source)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedSeedLoader: parse failed",
						"file", raw.Path, "seed", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedSeedLoader", Keyword: "seed", Name: slice.Name, File: raw.Path, Phase: "parse", Err: err.Error()})
				continue
			}
			// A @disabled seed is skipped entirely (never materialised),
			// the provider-lifecycle contract (#2606). Not a LoadReport
			// skip: disabling is intentional, not a load failure.
			if astDecl.Disabled {
				if logger != nil {
					logger.Debug("memql.unifiedSeedLoader: skipping @disabled seed",
						"seed", slice.Name)
				}
				continue
			}
			decl, err := seedDeclASTToInternal(astDecl)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedSeedLoader: convert failed",
						"file", raw.Path, "seed", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedSeedLoader", Keyword: "seed", Name: slice.Name, File: raw.Path, Phase: "convert", Err: err.Error()})
				continue
			}
			def, err := compileSeedDecl(decl)
			if err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedSeedLoader: compile failed",
						"file", raw.Path, "seed", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedSeedLoader", Keyword: "seed", Name: slice.Name, File: raw.Path, Phase: "compile", Err: err.Error()})
				continue
			}
			def.Origin = origin

			// Resolve @templateFile sidecar -- contents land in the
			// body under "systemPrompt" (when not already set). This
			// matches the agent-loader convention; the materializer
			// just writes whatever's in the body to the row.
			if def.TemplateFile != "" {
				if _, alreadySet := def.Body.fields["systemPrompt"]; !alreadySet {
					dir := path.Dir(raw.Path)
					tmplPath := path.Join(dir, def.TemplateFile)
					data, rErr := fs.ReadFile(tree, tmplPath)
					if rErr != nil {
						if logger != nil {
							logger.Warn("memql.unifiedSeedLoader: templateFile resolve failed",
								"file", raw.Path, "seed", slice.Name, "templateFile", def.TemplateFile,
								"resolvedTo", tmplPath, "error", rErr)
						}
						rep.AddSkip(baseloader.Skip{Component: "memql.unifiedSeedLoader", Keyword: "seed", Name: slice.Name, File: raw.Path, Phase: "template", Err: rErr.Error()})
						continue
					}
					source := strings.TrimSpace(string(data))
					if source == "" {
						if logger != nil {
							logger.Warn("memql.unifiedSeedLoader: templateFile is empty",
								"file", raw.Path, "seed", slice.Name, "templateFile", tmplPath)
						}
						rep.AddSkip(baseloader.Skip{Component: "memql.unifiedSeedLoader", Keyword: "seed", Name: slice.Name, File: raw.Path, Phase: "template", Err: "templateFile is empty: " + tmplPath})
						continue
					}
					// Inject systemPrompt at the body's top level so
					// the materializer's downcast into row payload
					// includes it like any other field.
					def.Body.keys = append(def.Body.keys, "systemPrompt")
					def.Body.fields["systemPrompt"] = seedValue{kind: seedString, str: source}
				}
			}

			if err := registry.Upsert(def); err != nil {
				if logger != nil {
					logger.Warn("memql.unifiedSeedLoader: registry upsert failed",
						"file", raw.Path, "seed", slice.Name, "error", err)
				}
				rep.AddSkip(baseloader.Skip{Component: "memql.unifiedSeedLoader", Keyword: "seed", Name: slice.Name, File: raw.Path, Phase: "register", Err: err.Error()})
				continue
			}
			total++
		}
	}
	rep.AddRegistered("seeds", total)
	if logger != nil {
		logger.Info("memql.unifiedSeedLoader: registered",
			"component", "memql.unifiedSeedLoader", "count", total)
	}
	return total, nil
}

// resolveUnifiedPromptTemplate mirrors resolvePromptDeclTemplate but
// reads .tmpl sidecars from dsl.Tree() at the prompt's relative
// path.
func resolveUnifiedPromptTemplate(decl *promptDecl, memqlPath string, tree fs.FS) (string, error) {
	if decl.templateFile != "" {
		dir := path.Dir(memqlPath)
		tmplPath := path.Join(dir, decl.templateFile)
		data, err := fs.ReadFile(tree, tmplPath)
		if err != nil {
			return "", fmt.Errorf("read templateFile %q (resolved to %q): %w", decl.templateFile, tmplPath, err)
		}
		source := strings.TrimSpace(string(data))
		if source == "" {
			return "", fmt.Errorf("templateFile %q is empty", tmplPath)
		}
		return source, nil
	}
	if decl.templateSource != "" {
		return decl.templateSource, nil
	}
	return "", fmt.Errorf("prompt %q: template or templateFile is required", decl.name)
}

// providerDeclToProviderConfig translates the langparser-produced
// AST node into the *ProviderConfig the loader registers. The
// validation rules mirror what the legacy parseProviderMemQL applied
// at the end of its parse: @type is required unless the provider is
// @base (vendor-level metadata) or @extends another provider (in
// which case the parent supplies the type); @model is required
// unless the provider is @base. Auth and Params maps are aliased
// straight through -- the env() resolution + base-extends merge
// happens later in this loader's pass 2.
func providerDeclToProviderConfig(decl *ast.ProviderDecl) (*ProviderConfig, error) {
	if decl == nil {
		return nil, fmt.Errorf("provider declaration is nil")
	}
	if decl.Vendor == "" && decl.Extends == "" && !decl.IsBase {
		return nil, fmt.Errorf("provider %q: @vendor is required -- name the vendor (\"OpenAI\" or \"Anthropic\"), or @extends a base provider that does", decl.Name)
	}
	if decl.Model == "" && !decl.IsBase {
		return nil, fmt.Errorf("provider %q: @model is required", decl.Name)
	}
	return &ProviderConfig{
		Name:        decl.Name,
		Type:        decl.Vendor,
		Model:       decl.Model,
		Auth:        decl.Auth,
		Params:      decl.Params,
		Default:     decl.IsDefault,
		Modality:    decl.Modality,
		Description: languageParser.EffectiveDescription(decl.DocComment, decl.Description),
		Base:        decl.IsBase,
		Extends:     decl.Extends,
		Disabled:    decl.Disabled,
	}, nil
}

// resolveProviderExtends fills in fields a child provider didn't
// declare explicitly by copying from the @extends base. The DSL
// convention is "base carries vendor-wide auth + the canonical
// @type; children pin a model and override params." Without this
// step, children that omit @type (most of them) boot with Type=""
// and newAIProvider rejects with "unsupported provider type" --
// and children that omit auth (every one of them) fail with
// "missing auth.apiKey".
//
// Only fields the child left empty get filled. An explicit
// declaration on the child always wins -- @extends is inheritance,
// not override.
//
// File-order assumption: the base must be registered before the
// child. providers.memql keeps bases at the top of each vendor
// block, so the linear loader walk satisfies this naturally. A
// future split that disturbs the ordering would surface as
// "missing auth.apiKey" on the first call after rebuild; in that
// case the fix is either re-ordering the file or doing a two-pass
// resolve (bases first, then children).
func resolveProviderExtends(cfg *ProviderConfig, registry *ProviderRegistry) {
	if cfg == nil || registry == nil {
		return
	}
	parentName := strings.TrimSpace(cfg.Extends)
	if parentName == "" {
		return
	}
	parent, ok := registry.Entry(parentName)
	if !ok || parent == nil {
		return
	}
	if cfg.Type == "" {
		cfg.Type = parent.Config.Type
	}
	if len(cfg.Auth) == 0 && len(parent.Config.Auth) > 0 {
		cfg.Auth = make(map[string]string, len(parent.Config.Auth))
		for k, v := range parent.Config.Auth {
			cfg.Auth[k] = v
		}
	} else if len(parent.Config.Auth) > 0 {
		// Merge: parent fields the child didn't supply.
		for k, v := range parent.Config.Auth {
			if _, exists := cfg.Auth[k]; !exists {
				cfg.Auth[k] = v
			}
		}
	}
}
