package packages

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/memql"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// A NODE STARTS WHATEVER A PACKAGE STAGED, AND THE ENGINE'S CONSTRUCTS STAY THE
// ENGINE'S.
//
// These mount runtime domains the way a node mounts staged packages -- under
// MEMQL_DSL_PATH, through the runtime mount -- run what a node runs before its
// first loader (AdmitRuntimeDomains), and then validate the tree the node would
// load the way its start does.

// mountRuntimeDomains mounts every domain of domains under one MEMQL_DSL_PATH
// root; each maps a file name to its body. Every domain gets a language line.
func mountRuntimeDomains(t *testing.T, domains map[string]map[string]string) []string {
	t.Helper()
	root := t.TempDir()
	for domain, files := range domains {
		dir := filepath.Join(root, domain)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, ok := files["memql.toml"]; !ok {
			files["memql.toml"] = languageLine
		}
		for name, body := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		domain := domain
		t.Cleanup(func() { memqldsl.UnregisterTree(domain) })
	}
	t.Setenv("MEMQL_DSL_PATH", root)
	mounted := memqldsl.MountRuntimeDomainsFromEnv(nil)
	sort.Strings(mounted)
	return mounted
}

func leftOutNames(out []LeftOutDomain) []string {
	names := make([]string, 0, len(out))
	for _, d := range out {
		names = append(names, d.Domain)
	}
	sort.Strings(names)
	return names
}

func mountedNow(domain string) bool {
	for _, d := range memqldsl.RuntimeDomains() {
		if d == domain {
			return true
		}
	}
	return false
}

// startsAndKeeps validates the tree a node would now load and asserts it
// starts and that each named engine builtin resolves, by its bare name, to the
// engine's own construct.
func startsAndKeeps(t *testing.T, engineBuiltins map[string]string) {
	t.Helper()
	v := memql.ValidateTree(nil, memqldsl.Tree())
	if v.StopsNode() {
		t.Fatalf("the node would not start: fatal %+v, refusals %+v", v.Fatal, v.Refusals)
	}
	for name, origin := range engineBuiltins {
		fn, err := v.Functions.Get(name)
		if err != nil {
			t.Errorf("the engine's %s no longer resolves by its name: %v", name, err)
			continue
		}
		if !strings.Contains(fn.Origin, origin) {
			t.Errorf("%s resolves to %s, want the engine's (%s)", name, fn.Origin, origin)
		}
	}
}

func TestADomainTakingAnEngineNameOrExecutorIsLeftOutAndTheEnginesIsKept(t *testing.T) {
	mounted := mountRuntimeDomains(t, map[string]map[string]string{
		"zztakesname": {
			"concepts.memql": validConcepts,
			"builtins.memql": strings.Replace(unboundBuiltin, "builtin acmeLookup", "builtin siteArchive", 1),
		},
		"zzrebinds": {
			"concepts.memql": validConcepts,
			"builtins.memql": rebindingBuiltin,
		},
		"zzownbinding": {
			"concepts.memql": validConcepts,
			"builtins.memql": unboundBuiltin,
		},
	})
	if len(mounted) != 3 {
		t.Fatalf("mounted %v", mounted)
	}
	// What a node met without this: with the domain mounted the engine's
	// builtin no longer resolves by its name.
	if v := memql.ValidateTree(nil, memqldsl.Tree()); v.Functions == nil {
		t.Fatalf("precondition: the tree did not load: %+v", v.Fatal)
	} else if _, err := v.Functions.Get("siteArchive"); err == nil {
		t.Fatal("precondition: the engine's builtin still resolves by its bare name beside a second one")
	}
	left := AdmitRuntimeDomains(nil)
	if got := leftOutNames(left); strings.Join(got, ",") != "zzrebinds,zztakesname" {
		t.Fatalf("left out %v, want the domain taking an engine name and the one re-binding an engine executor", got)
	}
	if mountedNow("zztakesname") || mountedNow("zzrebinds") {
		t.Fatal("a left-out domain is still mounted")
	}
	if !mountedNow("zzownbinding") {
		t.Fatal("a domain binding an executor nothing of the engine's binds was left out")
	}
	startsAndKeeps(t, map[string]string{"siteArchive": "platform/builtins.memql"})
	if LeftOutDomains()[0].Reason == "" {
		t.Error("a left-out domain carries no reason")
	}
}

func TestADomainAStrictStartRefusesIsLeftOutAndTheNodeStarts(t *testing.T) {
	mountRuntimeDomains(t, map[string]map[string]string{
		"zzbracenextline": {
			"concepts.memql":    validConcepts,
			"logic.memql":       "/// Does nothing.\nlogic zzNoop {\n  return true\n}\n",
			"automations.memql": "/// An automation.\n@trigger(schedule=\"0 0 3 * * *\")\nautomation zzNightlyBraces\n{\n  run := logic zzNoop()\n}\n",
		},
		"zzbadconcept": {"concepts.memql": bootRefusingConcepts},
		"zzfine":       {"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gizmo", 1)},
	})
	left := AdmitRuntimeDomains(nil)
	if got := leftOutNames(left); strings.Join(got, ",") != "zzbadconcept,zzbracenextline" {
		t.Fatalf("left out %v, want the two domains a strict start refuses", got)
	}
	if !mountedNow("zzfine") {
		t.Fatal("a domain the start takes was left out")
	}
	startsAndKeeps(t, nil)
}

func TestARefusalOfTheEnginesOwnTreeIsNotHidden(t *testing.T) {
	// A compiled pack's broken construct stands in for the engine's own tree:
	// neither is a package's, and a refusal of either must still stop a node.
	memqldsl.RegisterTree("zzbrokenpack", fstest.MapFS{
		"memql.toml":     {Data: []byte(languageLine)},
		"concepts.memql": {Data: []byte(bootRefusingConcepts)},
	})
	t.Cleanup(func() { memqldsl.UnregisterTree("zzbrokenpack") })
	mountRuntimeDomains(t, map[string]map[string]string{
		"zzfine": {"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gizmo", 1)},
	})
	if left := AdmitRuntimeDomains(nil); len(left) != 0 {
		t.Fatalf("left out %v for a refusal that is not a package's", leftOutNames(left))
	}
	if v := memql.ValidateTree(nil, memqldsl.Tree()); !v.StopsNode() {
		t.Fatal("a refusal of a compiled pack no longer stops the node")
	}
}

func TestADomainNameTheMountCannotTakeIsLeftOutWithoutStoppingTheNode(t *testing.T) {
	mounted := mountRuntimeDomains(t, map[string]map[string]string{
		"campaigns ": {"automations.memql": "/// An automation.\n@trigger(schedule=\"0 0 3 * * *\")\nautomation zzSpaced {\n  run := logic zzNoop()\n}\n"},
		"Campaigns":  {"concepts.memql": validConcepts},
		"zzfine":     {"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gizmo", 1)},
	})
	if strings.Join(mounted, ",") != "zzfine" {
		t.Fatalf("mounted %v, want only the domain whose name is a domain's", mounted)
	}
}

func TestTwoDomainsSharingANameReachNeither(t *testing.T) {
	query := func(concept, shape string) string {
		return "/// Rows.\n@actor\nquery " + concept + " zzSharedRead {\n" +
			"  filter row => row.ownerUserId == actor.userId\n  paginate 20\n  shape " + shape + "\n}\n"
	}
	mountRuntimeDomains(t, map[string]map[string]string{
		"zzfirst": {
			"concepts.memql": validConcepts,
			"shapes.memql":   "@row\nshape widget zzFirstFull { }\n",
			"queries.memql":  query("widget", "zzFirstFull"),
		},
		"zzsecond": {
			"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gizmo", 1),
			"shapes.memql":   "@row\nshape gizmo zzSecondFull { }\n",
			"queries.memql":  query("gizmo", "zzSecondFull"),
		},
	})
	if got := leftOutNames(AdmitRuntimeDomains(nil)); strings.Join(got, ",") != "zzfirst,zzsecond" {
		t.Fatalf("left out %v, want both domains declaring the query", got)
	}
	v := memql.ValidateTree(nil, memqldsl.Tree())
	if v.StopsNode() {
		t.Fatalf("the node would not start: %+v %+v", v.Fatal, v.Refusals)
	}
	if _, err := v.Functions.Get("zzSharedRead"); err == nil {
		t.Fatal("a query name two domains declared resolves to one of them")
	}
}

func TestTwoDomainsSharingANameTheLaterWouldReplaceAreBothLeftOut(t *testing.T) {
	prompt := map[string]string{
		"prompts.memql":        "/// Greets.\n@level(\"fast\")\n@templateFile(\"prompts/zzGreet.tmpl\")\nprompt zzSharedGreeting {\n  name string! @description(\"Who.\")\n}\n",
		"prompts/zzGreet.tmpl": "Hello {{.name}}\n",
	}
	first := map[string]string{"concepts.memql": validConcepts}
	second := map[string]string{"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gizmo", 1)}
	for k, v := range prompt {
		first[k], second[k] = v, v
	}
	mountRuntimeDomains(t, map[string]map[string]string{"zzfirst": first, "zzsecond": second, "zzfine": {"concepts.memql": strings.Replace(validConcepts, "concept widget", "concept gadget", 1)}})
	if got := leftOutNames(AdmitRuntimeDomains(nil)); strings.Join(got, ",") != "zzfirst,zzsecond" {
		t.Fatalf("left out %v, want both domains declaring the prompt and no other", got)
	}
	startsAndKeeps(t, nil)
}

// AN AUTOMATION'S NAME IS THE AUTOMATION LOADER'S TO JUDGE, NOT ADMISSION'S.
// A runtime domain holding an automation named like one of the engine's is
// not left out whole: the automation loader leaves out that one automation,
// keeps the engine's, and loads the rest of the domain (engineNamesWin,
// component/automations/borrowed_name_test.go). One rule for the case, at one
// place.
func TestADomainWhoseAutomationTakesAnEngineNameIsKeptAndOnlyThatAutomationIsLeftOut(t *testing.T) {
	const engineName = "emailStatisticsRollupSweep" // dsl/campaigns/automations.memql
	automation := func(name string) string {
		return "/// An automation.\n@trigger(schedule=\"0 0 3 * * *\")\nautomation " + name + " {\n  run := logic zzNoop()\n}\n\n"
	}
	mountRuntimeDomains(t, map[string]map[string]string{
		"zzborrowsautomation": {
			"concepts.memql":    validConcepts,
			"logic.memql":       "/// Does nothing.\nlogic zzNoop {\n  return true\n}\n",
			"automations.memql": automation(engineName) + automation("zzOwnNightlySweep"),
		},
	})
	if left := AdmitRuntimeDomains(nil); len(left) != 0 {
		t.Fatalf("left out %v for an automation's name, which the automation loader judges alone", leftOutNames(left))
	}
	if !mountedNow("zzborrowsautomation") {
		t.Fatal("the domain was unmounted for an automation's name")
	}

	v := memql.ValidateTree(nil, memqldsl.Tree())
	if v.StopsNode() || v.Concepts == nil {
		t.Fatalf("the node would not start: fatal %+v, refusals %+v", v.Fatal, v.Refusals)
	}
	loaded, err := automations.NewLoader(automations.LoaderOptions{Registry: v.Concepts, Functions: v.Functions}).LoadFromTree(memqldsl.Tree())
	if err != nil {
		t.Fatalf("the automation load refused the tree: %v", err)
	}
	var engineCopies, ownSweep int
	for _, a := range loaded {
		switch a.Name {
		case engineName:
			if !strings.HasPrefix(a.Origin, "unified:campaigns/") {
				t.Errorf("%s loaded from %s, want only the engine's", engineName, a.Origin)
			}
			engineCopies++
		case "zzOwnNightlySweep":
			ownSweep++
		}
	}
	if engineCopies != 1 || ownSweep != 1 {
		t.Fatalf("loaded %d of %s and %d of the domain's own automation, want 1 and 1", engineCopies, engineName, ownSweep)
	}
}
