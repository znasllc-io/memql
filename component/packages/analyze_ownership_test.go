package packages

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/znasllc-io/memql/component/memql"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// A NAME AND A BINDING THE ENGINE USES ARE THE ENGINE'S.
//
// A package's DSL may declare its own constructs under its own names, call the
// engine's through `use`, and bind an executor no engine or pack construct
// binds. It may not take the bare name of an engine construct, nor bind an
// executor one of the engine's builtins binds: the analysis refuses both,
// naming the construct and what it takes, and accepts the same package written
// the legitimate way.

// problemWithCode is the one problem of rep carrying code and naming every
// fragment, or nil.
func problemWithCode(rep *Report, code string, fragments ...string) *Problem {
	for i := range rep.Problems {
		p := &rep.Problems[i]
		if p.Code != code {
			continue
		}
		all := true
		for _, f := range fragments {
			if !strings.Contains(p.Message, f) {
				all = false
			}
		}
		if all {
			return p
		}
	}
	return nil
}

// rebindingBuiltin is a package builtin binding the executor of the engine's
// siteArchive (dsl/platform/builtins.memql), with no requirement of its own.
const rebindingBuiltin = "/// Archives a site.\n" +
	"@executor(\"integration.packages.archiveSite\")\n" +
	"@args(profile=\"object\")\n" +
	"builtin acmeArchiveSite {\n" +
	"  siteId  string!  @description(\"The site.\")\n" +
	"}\n"

// unboundBuiltin binds an executor nothing of the engine's binds.
const unboundBuiltin = "/// Asks an integration made for clients.\n" +
	"@executor(\"integration.acmeclient.lookup\")\n" +
	"@args(profile=\"object\")\n" +
	"builtin acmeLookup {\n" +
	"  key  string!  @description(\"What to look up.\")\n" +
	"}\n"

// callingEnginesBuiltin calls the engine's siteArchive through `use`.
const callingEnginesBuiltin = "use platform.builtins.{ siteArchive }\n\n" +
	"/// Archives one of the caller's sites through the engine's own builtin.\n" +
	"logic acmeArchive {\n" +
	"  args {\n    siteId  string!\n  }\n" +
	"  archived := builtin siteArchive(siteId: args.siteId, confirmHostname: args.siteId)\n" +
	"  return archived\n" +
	"}\n"

func TestABuiltinBindingAnEnginesExecutorIsRefused(t *testing.T) {
	p := validPackage()
	p["dsl/acme/builtins.memql"] = file(rebindingBuiltin)
	rep, err := Analyze(p, Options{})
	if err == nil || rep.OK {
		t.Fatalf("a package builtin binding the executor of the engine's siteArchive was accepted (problems: %+v)", rep.Problems)
	}
	found := problemWithCode(rep, CodeDslExecutorTaken, "acmeArchiveSite", "integration.packages.archiveSite", "siteArchive", "platform/builtins.memql")
	if found == nil || !found.Fatal {
		t.Fatalf("want a fatal %s naming the builtin, the executor and the engine's construct to call instead: %+v", CodeDslExecutorTaken, rep.Problems)
	}
	if found.Scope != "dsl/acme/builtins.memql" {
		t.Errorf("the problem must be scoped to the declaring file, got %q", found.Scope)
	}
}

func TestAPackageCallingTheEnginesBuiltinThroughUseIsAccepted(t *testing.T) {
	p := validPackage()
	p["dsl/acme/logic.memql"] = file(callingEnginesBuiltin)
	if rep, err := Analyze(p, Options{}); err != nil || !rep.OK {
		t.Fatalf("a package calling the engine's builtin through use was refused: %v (problems: %+v)", err, rep.Problems)
	}
}

func TestABuiltinBindingAnExecutorNothingOfTheEnginesBindsIsAccepted(t *testing.T) {
	p := validPackage()
	p["dsl/acme/builtins.memql"] = file(unboundBuiltin)
	if rep, err := Analyze(p, Options{}); err != nil || !rep.OK {
		t.Fatalf("a package binding an executor no engine construct binds was refused: %v (problems: %+v)", err, rep.Problems)
	}
}

// takingPackages are packages each declaring one construct under the bare name
// of an engine construct of the same registry, by kind.
func takingPackages() map[string]struct {
	pkg       fstest.MapFS
	name      string
	ownerFile string
} {
	query := validPackage()
	query["dsl/acme/shapes.memql"] = file("@row\nshape widget acmeWidgetFull { }\n")
	query["dsl/acme/queries.memql"] = file("/// Widgets.\n@actor\nquery widget campaignsBrowse {\n" +
		"  filter row => row.ownerUserId == actor.userId\n  paginate 20\n  shape acmeWidgetFull\n}\n")
	builtin := validPackage()
	builtin["dsl/acme/builtins.memql"] = file(strings.Replace(unboundBuiltin, "builtin acmeLookup", "builtin siteArchive", 1))
	shape := validPackage()
	shape["dsl/acme/shapes.memql"] = file("@row\nshape widget quoteFull { }\n")
	return map[string]struct {
		pkg       fstest.MapFS
		name      string
		ownerFile string
	}{
		"query":   {query, "campaignsBrowse", "campaigns/browse.memql"},
		"builtin": {builtin, "siteArchive", "platform/builtins.memql"},
		"shape":   {shape, "quoteFull", "commerce/shapes.memql"},
	}
}

func TestAConstructTakingAnEngineConstructsNameIsRefusedByKind(t *testing.T) {
	for kind, tc := range takingPackages() {
		t.Run(kind, func(t *testing.T) {
			rep, err := Analyze(tc.pkg, Options{})
			if err == nil || rep.OK {
				t.Fatalf("a package %s named %s, the name of an engine construct, was accepted (problems: %+v)", kind, tc.name, rep.Problems)
			}
			found := problemWithCode(rep, CodeDslConstructNameTaken, kind, tc.name, "engine", tc.ownerFile)
			if found == nil || !found.Fatal {
				t.Fatalf("want a fatal %s naming the %s %s and saying the name is the engine's (%s): %+v", CodeDslConstructNameTaken, kind, tc.name, tc.ownerFile, rep.Problems)
			}
		})
	}
}

// mountInstalledDomain mounts one runtime domain the way a node mounts a
// staged package, holding files.
func mountInstalledDomain(t *testing.T, domain string, files map[string]string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, domain)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files["memql.toml"] = languageLine
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MEMQL_DSL_PATH", root)
	if got := memqldsl.MountRuntimeDomainsFromEnv(nil); len(got) != 1 || got[0] != domain {
		t.Fatalf("mounted %v, want [%s]", got, domain)
	}
	t.Cleanup(func() { memqldsl.UnregisterTree(domain) })
}

const sharedQueryDomain = "zzinstalledwidgets"

func sharedQueryFiles() map[string]string {
	return map[string]string{
		"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gadget", 1),
		"shapes.memql":   "@row\nshape gadget zzGadgetFull { }\n",
		"queries.memql": "/// Gadgets.\n@actor\nquery gadget acmeSharedRead {\n" +
			"  filter row => row.ownerUserId == actor.userId\n  paginate 20\n  shape zzGadgetFull\n}\n",
	}
}

func sharedQueryPackage() fstest.MapFS {
	p := validPackage()
	p["dsl/acme/shapes.memql"] = file("@row\nshape widget acmeWidgetFull { }\n")
	p["dsl/acme/queries.memql"] = file("/// Widgets.\n@actor\nquery widget acmeSharedRead {\n" +
		"  filter row => row.ownerUserId == actor.userId\n  paginate 20\n  shape acmeWidgetFull\n}\n")
	return p
}

func TestAConstructTakingAnotherInstalledDomainsNameIsRefused(t *testing.T) {
	mountInstalledDomain(t, sharedQueryDomain, sharedQueryFiles())
	rep, err := Analyze(sharedQueryPackage(), Options{})
	if err == nil || rep.OK {
		t.Fatalf("a package query sharing an installed domain's query name was accepted (problems: %+v)", rep.Problems)
	}
	found := problemWithCode(rep, CodeDslConstructNameTaken, "acmeSharedRead", "another DSL domain")
	if found == nil {
		t.Fatalf("want %s saying another domain declares the name: %+v", CodeDslConstructNameTaken, rep.Problems)
	}
	if strings.Contains(found.Message, sharedQueryDomain) {
		t.Errorf("the refusal names another package's domain: %q", found.Message)
	}
}

func TestARenameIntoANewDomainSaysTheOtherDomainIsThePackagesOwn(t *testing.T) {
	mountInstalledDomain(t, sharedQueryDomain, sharedQueryFiles())
	rep, err := Analyze(sharedQueryPackage(), Options{OwnDomains: []string{sharedQueryDomain}})
	if err == nil || rep.OK {
		t.Fatalf("a rename keeping the construct's name in both domains was accepted (problems: %+v)", rep.Problems)
	}
	if found := problemWithCode(rep, CodeDslConstructNameTaken, "acmeSharedRead", sharedQueryDomain, "this package deployed before"); found == nil {
		t.Fatalf("the refusal must say the other domain is this package's own, and what to do: %+v", rep.Problems)
	}
}

// A concept is held by its id. A package's concept that a namespace.pin moves
// into an engine domain's namespace, under the name of one of that domain's
// concepts, assembles the engine concept's id.
func TestAConceptAssemblingAnEngineConceptsIdIsRefused(t *testing.T) {
	p := validPackage()
	p["dsl/pinned/concepts.memql"] = file(strings.Replace(validConcepts, "concept widget", "concept artifact", 1))
	p["dsl/pinned/memql.toml"] = file(languageLine)
	p["dsl/pinned/namespace.pin"] = file("library\n")
	rep, err := Analyze(p, Options{})
	if err == nil || rep.OK {
		t.Fatalf("a package concept assembling the id of the engine's library artifact was accepted (problems: %+v)", rep.Problems)
	}
	if found := problemWithCode(rep, CodeDslConstructNameTaken, "v1:library:artifact", "library/concepts.memql"); found == nil || found.Scope != "dsl/pinned/concepts.memql" {
		t.Fatalf("want %s naming the id and the engine's concept, scoped to the package's file: %+v", CodeDslConstructNameTaken, rep.Problems)
	}
}

// AN AUTOMATION'S NAME HAS ONE RULE, AND IT IS ITS OWN. The ownership check
// judges every other kind; an automation's name is judged by
// memql.AutomationNameConflicts (analyze_automation_name_test.go). A package
// automation borrowing an engine automation's name is one problem under
// dsl_automation_name_taken, never a second one under another code, and the
// ownership check reports no automation at all -- which is also what keeps a
// node from leaving a whole domain out for a name the automation loader
// already leaves out alone.
func TestAnAutomationsNameIsJudgedOnceByItsOwnRule(t *testing.T) {
	const engineName = "emailStatisticsRollupSweep" // dsl/campaigns/automations.memql
	rep, err := Analyze(automationPackage(engineName), Options{})
	if err == nil || rep.OK {
		t.Fatalf("a package automation named %s, an automation of the engine's own, was accepted (problems: %+v)", engineName, rep.Problems)
	}
	var naming []Problem
	for _, p := range rep.Problems {
		if strings.Contains(p.Message, engineName) {
			naming = append(naming, p)
		}
	}
	if len(naming) != 1 || naming[0].Code != CodeDslAutomationNameTaken {
		t.Fatalf("want exactly one problem naming %s, under %s; got %+v", engineName, CodeDslAutomationNameTaken, naming)
	}

	dslTree, err := fs.Sub(automationPackage(engineName), DslRoot)
	if err != nil {
		t.Fatal(err)
	}
	result, err := memql.AnalyzePackageDSL(nil, dslTree)
	if err != nil {
		t.Fatalf("AnalyzePackageDSL: %v", err)
	}
	if len(result.AutomationNameConflicts) != 1 {
		t.Fatalf("the automation's own rule must report it once: %+v", result.AutomationNameConflicts)
	}
	for _, c := range result.OwnershipConflicts {
		if c.Kind == "automation" {
			t.Errorf("the ownership check judged an automation, a second check of the same case: %+v", c)
		}
	}
}
