package memql

// construct_ownership.go answers which constructs of a tree take what belongs
// to another: a bare name the engine's own tree or a compiled pack declares, an
// executor one of their builtins binds, or a bare name two other domains both
// declare.
//
// WHY BY BARE NAME, ACROSS NAMESPACES. Registries are keyed by namespace and
// name (memql#3897), but a construct is reached by its bare name wherever no
// namespace is written: a client's call, a generated tool's @handler, the
// engine's own Go, a prompt or a provider found by its name alone. Once two
// namespaces declare a name, the bare name resolves to neither, and for the
// kinds keyed by the bare name alone the later one read replaces the other. So
// a name the engine or a pack declares is theirs, and a name two other domains
// declare is neither's.
//
// WHY AN EXECUTOR. A builtin's requirements -- @requiresCapability, an
// organization target, @serverOnly -- belong to the construct, not to the Go
// handler it binds. A second builtin binding the same handler would reach it
// with none of them.
//
// The answer is a fact of the files: it is read from the declarations, where
// every loader reads them, and the owner of a declaration is the layer of the
// tree that serves its file (dsl.SourceOf), never a name its author chose.

import (
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"

	languageAst "github.com/znasllc-io/memql/component/language/ast"
	languageParser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/dslfs"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// OwnershipTaken names what a construct takes.
type OwnershipTaken string

const (
	// TakenEngineName: the construct's bare name is declared by the engine's
	// own tree or by a compiled pack, in another namespace, for a construct
	// found in the same registry.
	TakenEngineName OwnershipTaken = "engine_name"
	// TakenEngineExecutor: the builtin binds an executor a builtin of the
	// engine's own tree or of a compiled pack binds.
	TakenEngineExecutor OwnershipTaken = "engine_executor"
	// TakenSharedName: the construct's bare name is declared, for a construct
	// of the same registry, by another domain that is not the engine's or a
	// pack's.
	TakenSharedName OwnershipTaken = "shared_name"
)

// OwnershipConflict is one construct that takes what is another's.
type OwnershipConflict struct {
	Taken OwnershipTaken
	// Kind is the construct's keyword (builtin, query, concept, ...), Name
	// its bare name -- for a concept, the canonical id it assembles -- File
	// the tree-relative file that declares it, and Domain that file's
	// top-level domain directory.
	Kind   string
	Name   string
	File   string
	Domain string
	// Group is the registry the construct lands in (functions, shapes, ...).
	Group string
	// Executor is the executor a TakenEngineExecutor builtin binds.
	Executor string
	// OwnerKind, OwnerName and OwnerFile name the engine's or the pack's
	// construct, for TakenEngineName and TakenEngineExecutor.
	OwnerKind string
	OwnerName string
	OwnerFile string
	// OtherDomains are the other domains declaring the name, for
	// TakenSharedName, sorted. They may be another package's; a caller that
	// shows a conflict to a person names one only when it is that person's.
	OtherDomains []string
}

// ownershipKeywordGroups is every construct keyword whose declarations land in
// a registry a construct is found in by its bare name, with that registry. The
// struct-form keywords are the duplicate detector's (structFormKeywordGroups);
// a capability is found by its name too.
//
// A CONCEPT IS NOT HERE, because it is not found by its bare name: it is held
// and found by its canonical id, v1:<namespace>:<name>, and a bare concept
// name in a file resolves only against that file's own namespace and its `use`
// imports. Two namespaces each declaring a `widget` concept are two concepts.
// What a concept can take is the engine's or a pack's ID -- which a
// namespace.pin can make a package's concept assemble -- and that is checked
// by id (readOwnedDeclarations, group "concepts").
//
// AN AUTOMATION IS NOT HERE EITHER, because its name has a rule of its own,
// judged in one place at each end: the package analysis refuses a name another
// domain's automation holds (AutomationNameConflicts, dsl_automation_name_taken),
// and at load the engine's automation keeps its name and the other is left out
// ALONE (component/automations, engineNamesWin), never its whole domain. Reading
// automations here too would be a second check of the same case with a
// different answer at load.
var ownershipKeywordGroups = func() map[string]string {
	out := map[string]string{"capability": "capabilities"}
	for k, v := range structFormKeywordGroups {
		if k == "automation" {
			continue
		}
		out[k] = v
	}
	return out
}()

// OwnershipKinds lists the construct keywords ConstructOwnershipConflicts
// reads, sorted: the kinds a construct of the tree is found by its bare name in.
func OwnershipKinds() []string {
	out := []string{"concept", string(languageParser.FunctionTypeQuery), string(languageParser.FunctionTypeMutation), string(languageParser.FunctionTypeLogic)}
	for k := range ownershipKeywordGroups {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// executorAnnotation reads a builtin's `@executor("...")`.
var executorAnnotation = regexp.MustCompile(`@executor\(\s*"([^"]+)"`)

type ownedDeclaration struct {
	kind, group, name, file, domain, namespace, executor string
	owner                                                bool
}

// ConstructOwnershipConflicts reports every construct of tree that takes what
// is another's, sorted by file, then name.
//
// A declaration of the engine's own tree or of a compiled pack is an owner's
// and is never reported. A compiled pack's declarations are read whether the
// pack is enabled or not: its names are its own either way.
func ConstructOwnershipConflicts(tree fs.FS) []OwnershipConflict {
	decls := readOwnedDeclarations(tree)

	type keyed struct{ group, name string }
	byName := map[keyed][]ownedDeclaration{}
	executors := map[string]ownedDeclaration{}
	for _, d := range decls {
		k := keyed{d.group, d.name}
		byName[k] = append(byName[k], d)
		if d.owner && d.executor != "" {
			if _, seen := executors[d.executor]; !seen {
				executors[d.executor] = d
			}
		}
	}

	var out []OwnershipConflict
	for _, d := range decls {
		if d.owner {
			continue
		}
		var engine *ownedDeclaration
		others := map[string]struct{}{}
		for i, other := range byName[keyed{d.group, d.name}] {
			if other.namespace == d.namespace {
				continue // the same namespace is the duplicate detector's
			}
			if other.owner {
				if engine == nil {
					engine = &byName[keyed{d.group, d.name}][i]
				}
				continue
			}
			if other.domain != d.domain {
				others[other.domain] = struct{}{}
			}
		}
		base := OwnershipConflict{Kind: d.kind, Name: d.name, File: d.file, Domain: d.domain, Group: d.group}
		switch {
		case engine != nil:
			c := base
			c.Taken, c.OwnerKind, c.OwnerName, c.OwnerFile = TakenEngineName, engine.kind, engine.name, engine.file
			out = append(out, c)
		case len(others) > 0:
			c := base
			c.Taken = TakenSharedName
			for domain := range others {
				c.OtherDomains = append(c.OtherDomains, domain)
			}
			sort.Strings(c.OtherDomains)
			out = append(out, c)
		}
		if d.executor != "" {
			if owner, taken := executors[d.executor]; taken {
				c := base
				c.Taken, c.Executor = TakenEngineExecutor, d.executor
				c.OwnerKind, c.OwnerName, c.OwnerFile = owner.kind, owner.name, owner.file
				out = append(out, c)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Taken < out[j].Taken
	})
	return out
}

// readOwnedDeclarations reads every declaration of every kind in
// ownershipKeywordGroups, and of the function kinds, from every .memql file of
// tree, through its domain's edition, as the loaders read it. A disabled pack's
// files are read too (see ConstructOwnershipConflicts).
func readOwnedDeclarations(tree fs.FS) []ownedDeclaration {
	paths, err := dslfs.WalkMemqlFiles(tree)
	if err != nil {
		return nil
	}
	lines, _ := languageParser.ResolveLanguageLines(tree, memqldsl.EmbeddedTree{})
	var out []ownedDeclaration
	pins := map[string]string{}
	for _, p := range paths {
		f, openErr := tree.Open(p)
		if openErr != nil {
			continue
		}
		raw, readErr := io.ReadAll(f)
		f.Close()
		if readErr != nil {
			continue
		}
		prepared, prepErr := lines.Prepare(p, raw)
		if errors.Is(prepErr, languageParser.ErrLanguageLineRefused) || prepErr != nil {
			continue // Init refuses the file or its domain; nothing in it loads
		}
		content := string(prepared)
		source := memqldsl.SourceOf(tree, p)
		base := ownedDeclaration{
			file:      p,
			domain:    dslfs.RootDomainFromFilePath(p),
			namespace: dslfs.NamespaceFromFilePath(p),
			owner:     source == memqldsl.SourceEngine || source == memqldsl.SourcePack,
		}
		pin, seen := pins[base.namespace]
		if !seen {
			pin = namespacePin(tree, base.namespace)
			pins[base.namespace] = pin
		}
		if !base.owner {
			out = append(out, extractOwnedDeclarations(base, content, pin)...)
			continue
		}
		key := ownerFileKey{path: p, pin: pin, sum: sha256.Sum256(prepared)}
		if cached, ok := ownerFileDeclarations.Load(key); ok {
			out = append(out, cached.([]ownedDeclaration)...)
			continue
		}
		decls := extractOwnedDeclarations(base, content, pin)
		ownerFileDeclarations.Store(key, decls)
		out = append(out, decls...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].name < out[j].name
	})
	return out
}

// ownerFileDeclarations remembers the declarations of the engine's files and
// the compiled packs', by path, namespace pin and content. Those files are
// compiled into the binary, so every call reads the same bytes, and extracting
// their declarations was most of what a call cost: about a second of every
// package analysis on a laptop (2026-11-29). The content is part of the key,
// so a file whose bytes differ is read again. A candidate's files and an
// installed domain's are read on every call and never remembered
// (TestOwnershipReadsTheEnginesFilesOnce). The values are never modified: a
// call copies them into its own result.
var ownerFileDeclarations sync.Map // ownerFileKey -> []ownedDeclaration

// ownerFileKey names one engine or pack file's bytes.
type ownerFileKey struct {
	path, pin string
	sum       [sha256.Size]byte
}

// extractOwnedDeclarations is how readOwnedDeclarations reads one file: a
// variable so a test can count the files a call reads
// (TestOwnershipReadsTheEnginesFilesOnce).
var extractOwnedDeclarations = fileOwnedDeclarations

// fileOwnedDeclarations is every declaration of one file whose content is
// content, base carrying the file's path, domain, namespace and owner flag,
// and pin its namespace's pin.
func fileOwnedDeclarations(base ownedDeclaration, content, pin string) []ownedDeclaration {
	var out []ownedDeclaration
	p := base.file
	for _, s := range ExtractFunctionSlices(content) {
		switch s.Kind {
		case languageParser.FunctionTypeQuery, languageParser.FunctionTypeMutation, languageParser.FunctionTypeLogic:
			if s.Name != "" {
				d := base
				d.kind, d.group, d.name = string(s.Kind), "functions", s.Name
				out = append(out, d)
			}
		}
	}
	// A concept by the id it assembles, which is what it is held and
	// found by.
	conceptDecls, _ := ExtractConceptDecls(content)
	for _, decl := range conceptDecls {
		id, idErr := languageAst.AssembleConceptIdFromDeclInDir(decl, base.namespace, pin)
		if idErr != nil || id == "" {
			continue
		}
		d := base
		d.kind, d.group, d.name = "concept", "concepts", id
		out = append(out, d)
	}
	for keyword, group := range ownershipKeywordGroups {
		if !memqldsl.LoaderReadsConstruct(keyword, p) {
			continue // a kind's loader reads it from no other file
		}
		for _, s := range ExtractKeywordSlices(content, keyword) {
			if s.Name == "" {
				continue
			}
			d := base
			d.kind, d.group, d.name = keyword, group, s.Name
			if keyword == "builtin" {
				if m := executorAnnotation.FindStringSubmatch(languageParser.BlankComments(s.Source)); m != nil {
					d.executor = strings.TrimSpace(m[1])
				}
			}
			out = append(out, d)
		}
	}
	return out
}
