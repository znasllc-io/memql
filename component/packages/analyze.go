package packages

import (
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/compose/emaildoc"
	languageAst "github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/memql/dslimports"

	"github.com/znasllc-io/memql/packs/anchor"
)

// DslRoot is where DSL domains are discovered, mirroring MEMQL_DSL_PATH's own
// layout exactly (D2). Discovered, never declared: a dsl/<domain>/ directory
// already carries everything the engine needs to know about it, which is what
// makes the manifest's deployables list the only thing an author maintains.
const DslRoot = "dsl"

// GoPackDir is the one place a Go pack lives in a memql-project tree (D3).
const GoPackDir = "bff"

// EmailRoot is where a package's emails live (email as code): templates and a
// brand kit as files, discovered like dsl/ and declared nowhere.
const EmailRoot = "email"

// Options tunes an analysis pass.
type Options struct {
	// SourceVersion is the commit SHA or content hash the snapshot is, echoed
	// into the report. Analysis never derives it: the fetch stage knows what
	// it fetched, and a hash computed here would be a second answer to a
	// question that already has one.
	SourceVersion string
	// Limits bounds the tree. Zero fields take their defaults.
	Limits Limits
	// Logger receives the DSL gate's own diagnostics. Optional.
	Logger *slog.Logger
	// OwnDomains are the DSL domains this package has deployed before
	// (package.dslDomains). A deploy does not remove a domain the package no
	// longer ships, so a construct whose name one of them already declares is
	// told apart from one another package's domain declares: the repair is
	// the package's own.
	OwnDomains []string
}

// Analyze decides whether tree is a deployable package, and what deploying it
// would do.
//
// It ALWAYS returns a report, and returns an error only for the first FATAL
// problem. That pairing is deliberate: the pipeline lands the report on the
// deployment row so the OS can show every problem at once, and stamps the
// error's code as the row's typed refusal so a caller keying on one thing has
// one thing to key on. A caller that only wants the verdict reads err; a
// caller rendering the confirm gate reads the report.
//
// Nothing here writes, fetches, or reaches a cluster. That is D12: "this DSL
// would refuse boot" is an answer produced here, offline, before a pod is ever
// asked to run it.
func Analyze(tree fs.FS, opts Options) (*Report, error) {
	rep := &Report{
		SourceVersion: opts.SourceVersion,
		OK:            true,
		Deployables:   []DeployableReport{},
		DslDomains:    []DslDomainReport{},
		Problems:      []Problem{},
	}

	manifest, err := ReadManifest(tree)
	if err != nil {
		r := err.(*Refusal)
		rep.add(problemFrom(r, true))
		// No manifest means no package, and every rule below is a rule about
		// what the manifest declared. Reporting the Go pack or the DSL domains
		// of a tree that is not a package would describe something that cannot
		// deploy as though it nearly could.
		return rep, r
	}
	rep.Manifest = manifest
	rep.Name = manifest.Name
	rep.FormatVersion = manifest.FormatVersion

	analyzeDeployables(tree, manifest, rep)
	for i := range rep.Deployables {
		d := &rep.Deployables[i]
		if err := assetDeclaredLimits(d.Assets, opts.Limits); err != nil {
			d.Problem = ptr(problemFrom(refuseScoped(CodeSourceTooLarge, d.Name, "%v", err), true))
			rep.add(*d.Problem)
		}
		if len(d.Assets) > 0 {
			d.BuildPlan += "; imports " + plural(len(d.Assets), "external asset", "external assets") + " after build"
		}
	}
	analyzeGoPacks(tree, rep)
	analyzeDSL(tree, rep, opts)
	analyzeEmail(tree, rep)

	if p := rep.FirstFatal(); p != nil {
		return rep, &Refusal{Code: p.Code, Detail: p.Message, Scope: p.Scope}
	}
	return rep, nil
}

// analyzeDeployables validates every DECLARED deployable and works out its
// build plan.
func analyzeDeployables(tree fs.FS, manifest *Manifest, rep *Report) {
	for _, d := range manifest.Deployables {
		command, output := d.BuildPlanFor()
		dr := DeployableReport{
			Name:           d.Name,
			DisplayName:    d.DisplayName,
			Deployment:     d.Deployment,
			Kind:           d.Kind,
			Path:           d.Path,
			Command:        command,
			Output:         output,
			Binding:        d.Binding,
			Testing:        d.Testing,
			ResolutionTail: d.ResolutionTail,
			Assets:         d.Assets,
		}

		// THREE CASES FOR A KIND (design section B, D9), and the order is
		// the point: an offered kind, a kind the target model knows and does
		// not offer, and a kind nobody has heard of. The middle one is
		// checked FIRST because ValidKind is false for it too, and reading
		// `ios` as unknown would tell an author their roadmap item is a
		// typo. It is scoped to the app and NON-fatal -- the rest of the
		// package deploys around it, exactly as around a Go pack -- so its
		// path is not checked and its build plan is not worked out: nothing
		// here would run either.
		switch {
		case isKnownUnofferedKind(d.Kind):
			target := KnownUnofferedKinds[d.Kind]
			dr.Problem = ptr(problemFrom(refuseScoped(CodeDeployableTargetNotOffered, d.Name,
				"%s is not offered on this cluster yet. Its address will be %s, and nothing here serves one today; the rest of this package deploys around it.",
				target.Display, target.Address), false))

		case !ValidKind(d.Kind):
			dr.Problem = ptr(problemFrom(refuseScoped(CodeDeployableKindUnknown, d.Name,
				"deployable %q declares kind %q. This cluster serves %s, %s and %s.",
				d.Name, d.Kind, KindSPA, KindStatic, KindStorefront), true))

		case !isDirIn(tree, d.Path):
			dr.Problem = ptr(problemFrom(refuseScoped(CodeDeployablePathMissing, d.Name,
				"deployable %q points at %q, which is not a directory in this source.",
				d.Name, d.Path), true))

		}

		if dr.Problem == nil {
			// The D4 fast-path. Checked for index.html specifically rather
			// than for a non-empty directory: the publisher refuses an
			// index-less bundle anyway, so skipping the build on a `dist/`
			// holding leftovers would trade a build failure a person can read
			// for a publish failure three stages later that says less.
			if hasFileIn(tree, path.Join(d.Path, output, "index.html")) {
				dr.Prebuilt = true
				dr.BuildPlan = "prebuilt output found -- build skipped"
			} else {
				dr.BuildPlan = command + " (output: " + output + ")"
			}
		} else {
			dr.BuildPlan = "not analyzed -- see the problem on this deployable"
			if !dr.Problem.Fatal {
				dr.BuildPlan = "skipped -- not offered on this cluster yet"
			}
			rep.add(*dr.Problem)
		}

		rep.Deployables = append(rep.Deployables, dr)
	}
}

// isKnownUnofferedKind reports whether kind is one the target model has
// written down and not registered. Exact, like ValidKind: the manifest's kind
// values are lowercase literals, and a case-folded match here paired with an
// exact lookup at the use site would name a target with no display name.
func isKnownUnofferedKind(kind string) bool {
	_, ok := KnownUnofferedKinds[kind]
	return ok
}

// analyzeGoPacks records a Go pack and defers it (D3).
//
// Reported rather than ignored, and non-fatal rather than refusing: an author
// whose bff/ silently did not deploy would conclude the platform ran it. The
// per-half refusal says exactly which half was left out and where Go delivery
// happens today, and the rest of the package deploys around it.
func analyzeGoPacks(tree fs.FS, rep *Report) {
	if !hasFileIn(tree, path.Join(GoPackDir, "go.mod")) {
		return
	}
	note := "reported, not deployable through this path -- Go packs ship as engine images built by CI, and full Go delivery through packages is a later epic. Every other half of this package deploys."
	rep.GoPacks = append(rep.GoPacks, GoPackReport{
		Path:   GoPackDir,
		Module: goModulePath(tree, path.Join(GoPackDir, "go.mod")),
		Note:   note,
	})
	rep.add(problemFrom(refuseScoped(CodeGoPackNotDeployable, GoPackDir, "%s", note), false))
}

// analyzeEmail reads the package's email/ folder as the seed stage will
// (emaildoc.ReadPackageEmail) and reports what it holds and each file it will
// skip, by its path in the package. NEVER FATAL (see EmailReport). A folder
// that cannot be read at all is one problem naming it, so the confirm gate
// says why nothing will be seeded rather than saying nothing.
func analyzeEmail(tree fs.FS, rep *Report) {
	if !isDirIn(tree, EmailRoot) {
		return // no email/ -- the package deploys exactly as before
	}
	email := &EmailReport{Problems: []EmailProblem{}}
	rep.Email = email
	sub, err := fs.Sub(tree, EmailRoot)
	if err == nil {
		var (
			templates []emaildoc.PackageTemplate
			kit       *emaildoc.PackageKit
			problems  []emaildoc.PackageProblem
		)
		templates, kit, problems, err = emaildoc.ReadPackageEmail(sub)
		email.Templates, email.Kit = len(templates), kit != nil
		for _, p := range problems {
			email.Problems = append(email.Problems, EmailProblem{Path: path.Join(EmailRoot, p.Path), Message: p.Message})
		}
	}
	if err != nil {
		email.Templates, email.Kit = 0, false
		email.Problems = append(email.Problems, EmailProblem{Path: EmailRoot, Message: "The email folder can't be read, so no email will be seeded: " + err.Error()})
	}
}

// analyzeDSL discovers the package's DSL domains, counts what they hold, and
// runs the Init-grade gates strict boot runs (D12).
func analyzeDSL(tree fs.FS, rep *Report, opts Options) {
	logger := opts.Logger
	dslTree, err := fs.Sub(tree, DslRoot)
	if err != nil {
		return // no dsl/ -- an SPAs-only package, which is ordinary (D6)
	}
	if _, err := fs.ReadDir(dslTree, "."); err != nil {
		return
	}

	counts := countConstructs(dslTree)

	// THE ANALYZER MODELS AN ENGINE, and every published image links the
	// storefront packs with no build tag. Without this, a product domain
	// doing the one thing epic memql#5532 exists to enable -- relating a
	// client-specific field to a pack's concept -- comes back
	// "dsl_refuses_boot" against a tree that loads perfectly well on a real
	// node. Idempotent, because a node runs this analysis in-process while
	// already carrying the packs.
	anchor.Storefront()

	result, gateErr := memql.AnalyzePackageDSL(logger, dslTree)
	if gateErr != nil {
		rep.add(problemFrom(refuse(CodeDslRefusesBoot,
			"this cluster could not validate the package's DSL: %v", gateErr), true))
		return
	}

	reserved := make(map[string]struct{}, len(result.SkippedCore))
	for _, d := range result.SkippedCore {
		reserved[d] = struct{}{}
		rep.add(problemFrom(refuseScoped(CodeDslDomainReserved, d,
			"this package ships a DSL domain named %q, which is a name the engine already owns. The engine's own domain wins at boot and the package's would never load, so it is refused here instead of disappearing silently. Rename the domain.",
			d), true))
	}

	for _, p := range result.InvalidDomainNames {
		rep.add(problemFrom(refuseScoped(CodeDslDomainNameInvalid, path.Join(DslRoot, p.Name),
			"this package ships a DSL directory that cannot be a domain: %v. Nothing would be mounted under it. Rename the directory.",
			p.Err), true))
	}

	// An automation is found by its bare name across the whole cluster, so a
	// name belongs to one automation. This is the one check of an automation's
	// name: analyzeOwnership below judges every other kind, and no automation.
	for _, c := range result.AutomationNameConflicts {
		scope := path.Join(DslRoot, c.File)
		if c.Engine {
			rep.add(problemFrom(refuseScoped(CodeDslAutomationNameTaken, scope,
				"automation %q has the name of one of the engine's own automations (%s). The engine's automation keeps its name, so this one would never load. Rename the automation.",
				c.Name, c.EngineFile), true))
			continue
		}
		rep.add(problemFrom(refuseScoped(CodeDslAutomationNameTaken, scope,
			"automation %q has a name another DSL domain on this cluster already declares. Automations are found by their name alone, so only one of the two could be the automation the name reaches. Rename the automation.",
			c.Name), true))
	}

	analyzeOwnership(rep, result.OwnershipConflicts, opts.OwnDomains)

	// The automation loader's own checks, by its own code, over the tree this
	// pass validated: what a node's strict automation load would refuse, the
	// analysis refuses (dsl_refuses_boot below).
	result.Diagnostics = append(result.Diagnostics, candidateAutomationProblems(result, logger)...)

	domains := make([]string, 0, len(result.Mounted)+len(result.SkippedCore))
	domains = append(domains, result.Mounted...)
	domains = append(domains, result.SkippedCore...)
	sort.Strings(domains)
	for _, d := range domains {
		_, isReserved := reserved[d]
		dr := DslDomainReport{Domain: d, Reserved: isReserved}
		if !isReserved {
			// What an access gate bound to this domain's concepts records as
			// its domain (D5), taken by the engine from the concepts the
			// candidate's load produced: a namespace.pin moves it off the
			// directory's name, and a pin with no concept behind it is nothing.
			dr.Namespaces = result.Namespaces[d]
			if c, ok := counts[d]; ok {
				dr.Constructs = c.byKind
				dr.Files = c.files
				dr.FleetWorkflows = c.fleetWorkflows
			}
		}
		if dr.Constructs == nil {
			dr.Constructs = map[string]int{}
		}
		rep.DslDomains = append(rep.DslDomains, dr)
	}

	// A memql.toml at the root of dsl/ is read by no mount, so boot ignores
	// it: reported under its own code, and the package deploys. Refusing the
	// deploy for it, or listing it under "would refuse boot", would say
	// something untrue about a file nothing reads.
	if w := result.UnreadRootManifest; w != nil {
		rep.add(problemFrom(refuseScoped(CodeDslLanguageLineUnread, path.Join(DslRoot, w.File), "%s", w.Message), false))
	}

	if len(result.Diagnostics) > 0 {
		var b strings.Builder
		b.WriteString("this package's DSL would refuse boot. ")
		b.WriteString(plural(len(result.Diagnostics), "problem", "problems"))
		b.WriteString(":")
		for _, d := range result.Diagnostics {
			b.WriteString("\n  - ")
			if d.File != "" {
				b.WriteString(d.File)
				b.WriteString(": ")
			}
			b.WriteString(d.Message)
		}
		rep.add(problemFrom(refuse(CodeDslRefusesBoot, "%s", b.String()), true))
	}

	// LAST, so the engine's own refusals lead: they say the DSL does not load,
	// and a gate judged over a tree that does not load is judged over part of
	// it.
	analyzeAccessGates(rep, result.AccessGates)
}

// analyzeOwnership refuses every construct of the candidate that takes what is
// another's (memql.ConstructOwnershipConflicts), scoped to the file that
// declares it. An automation is not among them: its name is judged once,
// above, by memql.AutomationNameConflicts (dsl_automation_name_taken).
//
// A name another installed domain declares is named only when that domain is
// one this package deployed before: another package's domain is not this
// package's to read.
func analyzeOwnership(rep *Report, conflicts []memql.OwnershipConflict, ownDomains []string) {
	own := make(map[string]struct{}, len(ownDomains))
	for _, d := range ownDomains {
		own[d] = struct{}{}
	}
	for _, c := range conflicts {
		scope := path.Join(DslRoot, c.File)
		switch c.Taken {
		case memql.TakenEngineExecutor:
			rep.add(problemFrom(refuseScoped(CodeDslExecutorTaken, scope,
				"builtin %q binds the executor %q, which the engine's builtin %q (%s) binds. A gate belongs to the construct, not to the executor, so a second builtin of that executor would reach it without the requirements the engine's builtin carries; a node leaves this domain out. Call the engine's builtin instead: import it with use, and remove this builtin.",
				c.Name, c.Executor, c.OwnerName, c.OwnerFile), true))
		case memql.TakenEngineName:
			if c.Kind == "concept" {
				rep.add(problemFrom(refuseScoped(CodeDslConstructNameTaken, scope,
					"a concept in %s assembles the id %q, which the engine's own concept in %s holds. A concept is held and found by its id, so the engine's must be the one the id reaches; a node leaves this domain out. Give the concept another name, or remove the namespace.pin that moves it into the engine's namespace.",
					c.File, c.Name, c.OwnerFile), true))
				continue
			}
			rep.add(problemFrom(refuseScoped(CodeDslConstructNameTaken, scope,
				"%s %q has the name of the engine's own %s %q (%s). A construct is reached by its bare name wherever no namespace is written, so a name the engine uses is the engine's; a node leaves this domain out rather than let the name reach either. Rename the %s, or, if the engine's is what you meant, import it with use.",
				c.Kind, c.Name, c.OwnerKind, c.OwnerName, c.OwnerFile, c.Kind), true))
		case memql.TakenSharedName:
			var mine []string
			for _, d := range c.OtherDomains {
				if _, ok := own[d]; ok {
					mine = append(mine, d)
				}
			}
			if len(mine) > 0 {
				rep.add(problemFrom(refuseScoped(CodeDslConstructNameTaken, scope,
					"%s %q has a name the DSL domain %s already declares, and that domain is one this package deployed before. A deploy does not remove a domain the package no longer ships, so both would be on the cluster and the name would reach neither. Keep the %s in the domain that has it, or give it a new name here.",
					c.Kind, c.Name, strings.TrimSpace(namesPhrase("", "", mine)), c.Kind), true))
				continue
			}
			rep.add(problemFrom(refuseScoped(CodeDslConstructNameTaken, scope,
				"%s %q has a name another DSL domain on this cluster already declares. A construct is reached by its bare name wherever no namespace is written, so the name would reach neither. Rename the %s.",
				c.Kind, c.Name, c.Kind), true))
		}
	}
}

// candidateAutomationProblems runs the automation loader's checks over the
// tree the candidate pass validated and answers, as diagnostics, the problems
// in the candidate's own domains.
func candidateAutomationProblems(result memql.PackageDSLResult, logger *slog.Logger) []memql.LintDiagnostic {
	if result.Tree == nil || result.Concepts == nil || len(result.Mounted) == 0 {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	loader := automations.NewLoader(automations.LoaderOptions{Logger: logger, Registry: result.Concepts, Functions: result.Functions})
	problems, err := loader.CheckTree(result.Tree)
	own := make(map[string]struct{}, len(result.Mounted))
	for _, d := range result.Mounted {
		own[d] = struct{}{}
	}
	var out []memql.LintDiagnostic
	if err != nil {
		out = append(out, memql.LintDiagnostic{Message: "the automation loader could not read the tree: " + err.Error(), Severity: memql.LintSeverityError})
	}
	for _, p := range problems {
		domain, _, _ := strings.Cut(path.Clean(p.Path), "/")
		if _, mine := own[domain]; !mine {
			continue
		}
		msg := "automation"
		if p.Name != "" {
			msg += " " + strconv.Quote(p.Name)
		}
		msg += " [" + p.Phase + "]: " + p.Err
		out = append(out, memql.LintDiagnostic{File: p.Path, Message: msg, Severity: memql.LintSeverityError})
	}
	return out
}

// analyzeAccessGates binds the candidate's access gates to the package that
// ships them (design record 2026-10-29, D5), before anything is staged.
//
// A gate opens at run time only when the construct's deployable is the site's
// own (packageDeployableName) and its domain is one the site's package ships.
// A gate that fails either could only ever answer 404, which looks exactly like
// a gate nobody wrote -- so it is refused here, where the author is reading, and
// not discovered by a visitor. The same two facts are what stop one product's
// construct from being reached through another product's code when two happen to
// share a gate or a deployable name.
//
// Each rule is judged on its own, so a construct wrong twice is reported
// twice: fixing one should not take a deploy to learn of the other.
func analyzeAccessGates(rep *Report, gates []memql.AccessGateEntry) {
	declared := make(map[string]struct{}, len(rep.Deployables))
	declaredNames := make([]string, 0, len(rep.Deployables))
	for _, d := range rep.Deployables {
		declared[d.Name] = struct{}{}
		declaredNames = append(declaredNames, d.Name)
	}
	shippedNames := dslDomainsFrom(rep)
	shipped := make(map[string]struct{}, len(shippedNames))
	for _, name := range shippedNames {
		shipped[name] = struct{}{}
	}

	for _, g := range gates {
		// The construct's file as the author's checkout spells it, which is
		// where the repair is.
		scope := path.Join(DslRoot, g.File)
		if _, ok := declared[g.Deployable]; !ok {
			rep.add(problemFrom(refuseScoped(CodeDslAccessGateForeignDeployable, scope,
				"the %s %q in %s is gated with @accessGate(deployable=%q, gate=%q), but this package's manifest declares no deployable of that name (%s). A site opens a gate only for the deployable name its own package gave it, so this %s could never be reached, and a name that happens to match another product's deployable must not cut a gate into somebody else's app. Name one of this package's own deployables in deployable=.",
				g.Kind, g.Construct, scope, g.Deployable, g.Gate, namesPhrase("it declares", "it declares no deployable at all", declaredNames), g.Kind), true))
		}
		if _, ok := shipped[g.Domain]; !ok {
			rep.add(problemFrom(refuseScoped(CodeDslAccessGateForeignDomain, scope,
				"the %s %q in %s is gated with @accessGate(deployable=%q, gate=%q), but it is bound to a concept of the DSL domain %q, which this package does not ship (%s). A site opens a gate only when its package ships the domain of the concept the construct is bound to, so a code for this gate could only ever answer 404. Bind the construct to a concept of one of this package's own domains.",
				g.Kind, g.Construct, scope, g.Deployable, g.Gate, g.Domain, namesPhrase("it ships", "it ships no domain at all", shippedNames)), true))
		}
	}
}

// namesPhrase renders `it declares "a" and "b"` -- or the sentence for none --
// for a refusal that has to show what the author could have written instead.
func namesPhrase(verb, none string, names []string) string {
	if len(names) == 0 {
		return none
	}
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	list := quoted[0]
	if last := len(quoted) - 1; last > 0 {
		list = strings.Join(quoted[:last], ", ") + " and " + quoted[last]
	}
	return verb + " " + list
}

// ---------------------------------------------------------------------------
// Construct counting
// ---------------------------------------------------------------------------

type domainCounts struct {
	fleetWorkflows []string
	byKind         map[string]int
	files          int
}

// countConstructs counts declarations per domain, from the PARSED tree rather
// than from a source scan.
//
// The count is a summary for a person deciding whether to deploy -- "this adds
// 14 concepts and 30 queries" is the answer a file count is not -- so it is
// best-effort by design: a file the parser cannot read contributes nothing
// here and is separately a hard diagnostic from the gate above, which is where
// a parse failure belongs.
func countConstructs(dslTree fs.FS) map[string]domainCounts {
	out := map[string]domainCounts{}
	tree, _ := dslimports.Load(dslTree)
	if tree == nil {
		return out
	}
	for p, file := range tree.Files {
		if file == nil {
			continue
		}
		domain, _, ok := strings.Cut(path.Clean(p), "/")
		if !ok || domain == "" {
			continue
		}
		dc, seen := out[domain]
		if !seen {
			dc = domainCounts{byKind: map[string]int{}}
		}
		dc.files++
		for _, def := range file.Definitions {
			if kind := constructKind(def); kind != "" {
				dc.byKind[kind]++
			}
			if name := deployerFleetWorkflow(def); name != "" {
				dc.fleetWorkflows = append(dc.fleetWorkflows, name)
			}
		}
		sort.Strings(dc.fleetWorkflows)
		out[domain] = dc
	}
	return out
}

// deployerFleetWorkflow is the name of the automation a parsed definition declares
// @usesDeployerFleet on, or "". The compiler reads the flag off either the wrapper
// or the body, so this does.
func deployerFleetWorkflow(def languageAst.Node) string {
	fn, ok := def.(*languageAst.FunctionDef)
	if !ok {
		return ""
	}
	body, ok := fn.Body.(*languageAst.AutomationDef)
	if !ok {
		return ""
	}
	for _, attrs := range [][]*languageAst.Attribute{fn.Attributes, body.Attributes} {
		for _, attr := range attrs {
			if attr != nil && attr.Name == "usesDeployerFleet" {
				return fn.Name
			}
		}
	}
	return ""
}

// constructKind names the DSL construct a parsed definition is, or "" for a
// node that is not a declaration (an import, a stray expression).
func constructKind(def languageAst.Node) string {
	switch d := def.(type) {
	case *languageAst.ConceptDecl:
		return "concept"
	case *languageAst.ShapeDecl:
		return "shape"
	case *languageAst.SpecDecl:
		return "spec"
	case *languageAst.BuiltinDecl:
		return "builtin"
	case *languageAst.PromptDecl:
		return "prompt"
	case *languageAst.ProviderDecl:
		return "provider"
	case *languageAst.ToolDecl:
		return "tool"
	case *languageAst.PolicyDecl:
		return "policy"
	case *languageAst.RuleDecl:
		return "rule"
	case *languageAst.SeedDecl:
		return "seed"
	case *languageAst.ActionDecl:
		return "action"
	case *languageAst.CapabilityDecl:
		return "capability"
	case *languageAst.AutomationDef:
		return "automation"
	case *languageAst.FunctionDef:
		// One AST node covers query / mutation / logic / spec / tool /
		// automation, so the kind is the field, not the type.
		if d.Type != "" {
			return string(d.Type)
		}
		return "function"
	}
	return ""
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

func isDirIn(tree fs.FS, p string) bool {
	clean := strings.TrimSpace(p)
	if clean == "" || !fs.ValidPath(path.Clean(clean)) {
		return false
	}
	info, err := fs.Stat(tree, path.Clean(clean))
	return err == nil && info.IsDir()
}

func hasFileIn(tree fs.FS, p string) bool {
	clean := path.Clean(strings.TrimSpace(p))
	if clean == "" || !fs.ValidPath(clean) {
		return false
	}
	info, err := fs.Stat(tree, clean)
	return err == nil && !info.IsDir()
}

func hasBinding(b *ManifestBinding) bool {
	return b != nil && strings.TrimSpace(b.Store) != ""
}

// goModulePath reads the module line out of a go.mod, for the report only.
func goModulePath(tree fs.FS, p string) string {
	raw, err := fs.ReadFile(tree, p)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return itoa(n) + " " + many
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func ptr[T any](v T) *T { return &v }
