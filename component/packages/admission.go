package packages

import (
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/memql"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// A RUNTIME DOMAIN THE ENGINE CANNOT LOAD IS LEFT OUT, AND THE NODE STARTS.
//
// A runtime domain is a package's staged DSL, mounted from MEMQL_DSL_PATH. Its
// analysis refuses at deploy what a node could not load, but a cluster can
// hold a domain no analysis judged by the rules it now holds -- one staged by
// an earlier engine, or one staged past an analysis -- and a node starting on
// it must not stop because of it. So before anything loads the tree, a node
// judges each runtime domain and unmounts the ones it cannot take:
//
//   - a domain with a construct that takes what is the engine's or a pack's
//     (memql.ConstructOwnershipConflicts): a bare name of one of their
//     constructs, or an executor one of their builtins binds. The whole domain
//     is left out, because what else in it depends on the construct cannot be
//     told apart for every kind, and the engine's construct must be the one the
//     name reaches whatever order the tree is read in;
//   - the domains sharing a bare name: none of them is the construct the name
//     reaches, and a call by the name must not reach another organization's,
//     so all are left out -- whichever was read later would otherwise replace
//     the other in a registry keyed by the bare name, and in one keyed by
//     namespace the constructs the name made ambiguous (a generated tool's
//     handler) refuse the start.
//   - a domain a strict start would refuse: the tree is validated the way a
//     node's start validates it, and when the engine's own tree and its packs
//     validate alone, the runtime domains are added back one at a time and
//     each one the start would refuse is left out.
//
// AN AUTOMATION'S NAME IS NOT JUDGED HERE. It has a rule of its own, and the
// ownership check reads no automation: the automation loader leaves out, alone,
// an automation holding the name of one of the engine's (component/automations,
// engineNamesWin), and keeps the rest of its domain; automations of two other
// domains that share a name are both kept, and the package analysis is where
// such a name is refused (dsl_automation_name_taken).
//
// A refusal caused by the engine's own tree or a compiled pack still stops the
// node, exactly as before: nothing here hides it.

// LeftOutDomain is one runtime domain a node unmounted before loading.
type LeftOutDomain struct {
	Domain string
	// Reason says why, for a person reading the log.
	Reason string
}

var (
	leftOutMu      sync.Mutex
	leftOutDomains []LeftOutDomain
)

// LeftOutDomains answers the runtime domains this process left out at start,
// sorted by domain.
func LeftOutDomains() []LeftOutDomain {
	leftOutMu.Lock()
	defer leftOutMu.Unlock()
	return append([]LeftOutDomain(nil), leftOutDomains...)
}

// AdmitRuntimeDomains judges every mounted runtime domain and unmounts each one
// a node cannot take, before anything loads the tree. It must run after the
// runtime mount (dsl.MountRuntimeDomainsFromEnv) and before the first loader.
// It answers what it left out, and logs each at Error.
func AdmitRuntimeDomains(logger *slog.Logger) []LeftOutDomain {
	runtime := memqldsl.RuntimeDomains()
	if len(runtime) == 0 {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	left := map[string]string{}
	leave := func(domain, reason string) {
		if _, already := left[domain]; !already {
			left[domain] = reason
		}
	}
	isRuntime := map[string]bool{}
	for _, d := range runtime {
		isRuntime[d] = true
	}

	for _, c := range memql.ConstructOwnershipConflicts(memqldsl.Tree()) {
		if !isRuntime[c.Domain] {
			continue
		}
		switch c.Taken {
		case memql.TakenEngineName:
			leave(c.Domain, c.Kind+" "+quote(c.Name)+" in "+c.File+" has the name of the engine's own "+c.OwnerKind+" ("+c.OwnerFile+")")
		case memql.TakenEngineExecutor:
			leave(c.Domain, "builtin "+quote(c.Name)+" in "+c.File+" binds the executor "+quote(c.Executor)+", which the engine's builtin "+quote(c.OwnerName)+" ("+c.OwnerFile+") binds")
		case memql.TakenSharedName:
			leave(c.Domain, c.Kind+" "+quote(c.Name)+" in "+c.File+" has a name another domain on this node declares, so it reaches neither")
			for _, other := range c.OtherDomains {
				if isRuntime[other] {
					leave(other, c.Kind+" "+quote(c.Name)+" is declared by another domain on this node too, so it reaches neither")
				}
			}
		}
	}

	validate := func(leftOut map[string]bool) bool {
		tree := memqldsl.TreeWithout(leftOut)
		v := memql.ValidateTree(logger, tree)
		if v.StopsNode() {
			return false
		}
		if v.Concepts == nil {
			return true
		}
		loader := automations.NewLoader(automations.LoaderOptions{Logger: logger, Registry: v.Concepts, Functions: v.Functions})
		problems, err := loader.CheckTree(tree)
		return err == nil && (len(problems) == 0 || memql.DSLAllowSkips())
	}
	excluded := func(extra ...string) map[string]bool {
		out := make(map[string]bool, len(left)+len(extra))
		for d := range left {
			out[d] = true
		}
		for _, d := range extra {
			out[d] = true
		}
		return out
	}

	if !validate(excluded()) {
		all := excluded(runtime...)
		if validate(all) {
			// The engine's own tree and its packs start alone: what refuses
			// the start is in the runtime domains. Add them back one at a
			// time, to a fixed point, so a domain that needs another runtime
			// domain is judged with it.
			pending := []string{}
			for _, d := range runtime {
				if _, out := left[d]; !out {
					pending = append(pending, d)
				}
			}
			admitted := map[string]bool{}
			for progress := true; progress; {
				progress = false
				var still []string
				for _, d := range pending {
					trial := excluded(runtime...)
					for a := range admitted {
						delete(trial, a)
					}
					delete(trial, d)
					if validate(trial) {
						admitted[d] = true
						progress = true
						continue
					}
					still = append(still, d)
				}
				pending = still
			}
			for _, d := range pending {
				leave(d, "a node's start refuses its DSL; run the package analysis on it to see each problem")
			}
		}
		// Otherwise the engine's own tree or a pack refuses the start, and the
		// loaders below stop the node naming it, as they always have.
	}

	var out []LeftOutDomain
	for domain, reason := range left {
		memqldsl.UnregisterTree(domain)
		out = append(out, LeftOutDomain{Domain: domain, Reason: reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	for _, d := range out {
		logger.Error("runtime DSL domain left out: this node cannot take it, and starts without it",
			"component", "packages.admission",
			"domain", d.Domain,
			"reason", d.Reason,
			"effect", "nothing in the domain is loaded; the engine's own constructs are unchanged. Fix the package and deploy it again: its analysis names every problem")
	}
	leftOutMu.Lock()
	leftOutDomains = append(leftOutDomains[:0], out...)
	leftOutMu.Unlock()
	return out
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }
